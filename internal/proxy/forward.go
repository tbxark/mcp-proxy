package proxy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

type forwardedResult interface {
	*mcp.CallToolResult | *mcp.GetPromptResult | *mcp.ReadResourceResult
	NeedsInput() bool
}

// forward handles tools, prompts and resources that can request another round.
func forward[T forwardedResult](
	ctx context.Context, c *downstream, params *mcp.MultiRoundTripParams,
	do func(context.Context, *client.Client) (T, error),
) (T, error) {
	return forwardWithRecovery(ctx, c, func(ctx context.Context, cl *client.Client) (T, error) {
		return sendRequest(ctx, cl, params, do)
	})
}

// forwardWithRecovery bounds each attempt and retries once only when the
// downstream rejected the request because its session had ended.
func forwardWithRecovery[T any](ctx context.Context, c *downstream, do func(context.Context, *client.Client) (T, error)) (T, error) {
	var zero T
	cl := c.getClient()
	if cl == nil {
		return zero, errors.New("downstream is not connected")
	}
	callCtx, cancel := c.withRequestTimeout(ctx)
	result, err := do(callCtx, cl)
	cancel()
	if err == nil {
		return result, nil
	}
	if live := c.recoverSession(cl, err); live != nil {
		retryCtx, retryCancel := c.withRequestTimeout(ctx)
		defer retryCancel()
		result, err = do(retryCtx, live)
	}
	return result, redact.Error(err)
}

// sendRequest relays a single round of a modern tool or prompt exchange.
// Each request carries its own capabilities, state and answers, even when
// the downstream connection is shared or replaced between rounds.
func sendRequest[T forwardedResult](
	ctx context.Context, cl *client.Client, params *mcp.MultiRoundTripParams,
	do func(context.Context, *client.Client) (T, error),
) (T, error) {
	var zero T
	// Resource handlers return only contents and cannot relay input_required.
	_, resource := any(zero).(*mcp.ReadResourceResult)
	info := server.RequestProtocolInfoFromContext(ctx)
	if !resource && info != nil && info.Modern && mcp.IsModernProtocol(cl.ProtocolVersion()) {
		if caps := info.ClientCapabilities; caps != nil {
			input := mcp.ClientCapabilities{
				Elicitation: caps.Elicitation,
				Sampling:    caps.Sampling,
			}
			if caps.Roots != nil {
				// We can relay roots/list, but not roots/list_changed.
				input.Roots = new(*caps.Roots)
				input.Roots.ListChanged = false
			}
			ctx = client.WithRequestClientCapabilities(ctx, input)
		}
		return do(ctx, cl)
	}
	if params.RequestState != "" || len(params.InputResponses) != 0 {
		return zero, errors.New("cannot resume an input request on this connection")
	}

	// Manual round trips also disable mcp-go's load-shedding retries. Keep
	// its three-attempt limit under the same timeout when the caller cannot
	// handle the retry. Never turn a question into a legacy server request.
	// A session rebuild must start with the caller's original parameters.
	defer func() { params.RequestState = "" }()
	for range 3 {
		result, err := do(ctx, cl)
		if err != nil || !result.NeedsInput() {
			return result, err
		}
		var pending mcp.MultiRoundTripResult
		switch r := any(result).(type) {
		case *mcp.CallToolResult:
			pending = r.MultiRoundTripResult
		case *mcp.GetPromptResult:
			pending = r.MultiRoundTripResult
		case *mcp.ReadResourceResult:
			pending = r.MultiRoundTripResult
		}
		if len(pending.InputRequests) != 0 {
			return zero, errors.New("downstream requested input that cannot be forwarded")
		}
		params.RequestState = pending.RequestState
	}
	return zero, fmt.Errorf("%w: downstream is busy", client.ErrMaxInputRoundTripsExceeded)
}

// Stdio uses separate handshake, discovery and probe deadlines.
func (c *downstream) withRemoteTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.conf.TransportType == config.TransportStdio {
		return ctx, func() {}
	}
	return c.withRequestTimeout(ctx)
}

func (c *downstream) withRequestTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if c.conf.Timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, time.Duration(c.conf.Timeout))
}

func (c *downstream) callTool(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	request.Params.Meta = stripHopMeta(request.Params.Meta)
	return forward(ctx, c, &request.Params.MultiRoundTripParams, func(ctx context.Context, cl *client.Client) (*mcp.CallToolResult, error) {
		return cl.CallTool(ctx, request)
	})
}

// hopMetaKeys are the _meta fields that protocol version 2026-07-28 uses to
// carry per-connection state (SEP-2575). On a proxied request they describe the
// caller's connection to this proxy, not the proxy's connection to the
// downstream, so they must not be forwarded:
//
//   - On a legacy downstream connection mcp-go adds no envelope of its own, so
//     a modern caller's protocolVersion reaches a server that negotiated an
//     older version, next to an Mcp-Protocol-Version header naming that older
//     version. Strict servers, mcp-go's own streamable HTTP server included,
//     reject every such request as a header mismatch.
//   - On a modern downstream connection mcp-go overwrites protocolVersion,
//     clientCapabilities and clientInfo with its own, but a caller's logLevel,
//     serverInfo or subscriptionId would still leak through.
//
// The matching inbound HTTP headers are already dropped: mcp-go does not reuse
// the Header of a request that was decoded from the wire (outboundHeader).
var hopMetaKeys = []string{
	mcp.MetaKeyProtocolVersion,
	mcp.MetaKeyClientInfo,
	mcp.MetaKeyClientCapabilities,
	mcp.MetaKeyServerInfo,
	mcp.MetaKeyLogLevel,
	mcp.MetaKeySubscriptionID,
}

// stripHopMeta returns meta without hopMetaKeys, leaving the caller's value
// untouched. Everything else, such as progressToken or a traceparent, passes
// through.
func stripHopMeta(meta *mcp.Meta) *mcp.Meta {
	if meta == nil || len(meta.AdditionalFields) == 0 {
		return meta
	}
	stripped := *meta
	stripped.AdditionalFields = maps.Clone(meta.AdditionalFields)
	for _, k := range hopMetaKeys {
		delete(stripped.AdditionalFields, k)
	}
	if len(stripped.AdditionalFields) == 0 {
		stripped.AdditionalFields = nil
	}
	if stripped.ProgressToken == nil && stripped.AdditionalFields == nil {
		return nil
	}
	return &stripped
}

// readResource resolves the live client at call time so a reconnect is
// transparent to the handler. Like callTool it applies the configured
// per-request bound: an unanswered resource read occupies the single stdio
// channel and takes the whole downstream unhealthy for every caller.
func (c *downstream) readResource(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	if !c.resourceReadAllowed(request.Params.URI) {
		return nil, fmt.Errorf("resource %q is not available", request.Params.URI)
	}
	request.Params.Meta = stripHopMeta(request.Params.Meta)
	readResource, err := forward(ctx, c, &request.Params.MultiRoundTripParams, func(ctx context.Context, cl *client.Client) (*mcp.ReadResourceResult, error) {
		return cl.ReadResource(ctx, request)
	})
	if err != nil {
		return nil, err
	}
	return readResource.Contents, nil
}
