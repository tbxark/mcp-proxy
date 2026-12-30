package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
)

// The configured per-request bound must apply to resource reads, not
// only tool calls. A downstream that accepts a read and never answers used to
// hold the shared channel for the caller's whole deadline.
func TestResourceReadHonorsRequestTimeout(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	downstream.setResources("test://hang")
	downstream.hangMethodsNamed("resources/read")

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
		Timeout:       config.Duration(250 * time.Millisecond),
		Options:       &config.Options{},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	ctx := t.Context()
	if err := mcpClient.addToMCPServer(ctx, mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}

	callerCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	start := time.Now()
	_, err = mcpClient.readResource(callerCtx, mcp.ReadResourceRequest{
		Params: mcp.ReadResourceParams{URI: "test://hang"},
	})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("readResource succeeded against a downstream that never answers")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("readResource took %v; it ignored the configured request timeout", elapsed)
	}
}

// The prompt path must be bounded the same way.
func TestPromptGetHonorsRequestTimeout(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	downstream.setPrompts("hang")
	downstream.hangMethodsNamed("prompts/get")

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
		Timeout:       config.Duration(250 * time.Millisecond),
		Options:       &config.Options{},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	ctx := t.Context()
	if err := mcpClient.addToMCPServer(ctx, mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}

	callerCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	resp := proxyServer.HandleMessage(callerCtx, []byte(`{
		"jsonrpc": "2.0", "id": 1, "method": "prompts/get",
		"params": {"name": "hang"}
	}`))
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal prompts/get response: %v", err)
	}
	// The handler is bounded, so the call must have produced a JSON-RPC error
	// rather than blocking until the caller's 30s deadline.
	if !strings.Contains(string(raw), `"error"`) {
		t.Fatalf("prompts/get against a hanging downstream should error, got %s", raw)
	}
}

// End to end: the error a caller receives after a downstream transport
// failure must not contain the configured query credential.
func TestToolCallErrorRedactsURLCredential(t *testing.T) {
	t.Parallel()

	const secret = "SECRETTOKEN"
	downstream := newRawDownstream(t)
	downstream.setTools("alpha")

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		// The credential the docs recommend putting in the URL query.
		URL:     downstream.url + "?key=" + secret,
		Options: &config.Options{},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	ctx := t.Context()
	if err := mcpClient.addToMCPServer(ctx, mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}

	// Take the downstream away, then call the registered tool: the transport
	// failure embeds the credentialed URL in a *url.Error.
	downstream.close()

	resp := proxyServer.HandleMessage(ctx, []byte(`{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": {"name": "alpha", "arguments": {}}
	}`))
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal tools/call response: %v", err)
	}
	message := string(raw)
	if strings.Contains(message, secret) {
		t.Fatalf("caller-visible error disclosed the URL query credential: %s", message)
	}
	if !strings.Contains(message, `"error"`) {
		t.Fatalf("a call to a dead downstream should return an error, got %s", message)
	}
}

func TestStripHopMetaDropsConnectionEnvelope(t *testing.T) {
	t.Parallel()

	in := &mcp.Meta{
		ProgressToken: "p1",
		AdditionalFields: map[string]any{
			mcp.MetaKeyProtocolVersion:    mcp.ProtocolVersion20260728,
			mcp.MetaKeyClientInfo:         map[string]any{"name": "caller"},
			mcp.MetaKeyClientCapabilities: map[string]any{},
			mcp.MetaKeyServerInfo:         map[string]any{"name": "proxy"},
			mcp.MetaKeyLogLevel:           "debug",
			mcp.MetaKeySubscriptionID:     "7",
			"traceparent":                 "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		},
	}
	out := stripHopMeta(in)

	if out == nil || out.ProgressToken != "p1" {
		t.Fatalf("progressToken lost: %#v", out)
	}
	for _, key := range hopMetaKeys {
		if _, ok := out.AdditionalFields[key]; ok {
			t.Errorf("%s forwarded: %#v", key, out.AdditionalFields)
		}
	}
	if len(out.AdditionalFields) != 1 || out.AdditionalFields["traceparent"] == nil {
		t.Errorf("unrelated fields not passed through: %#v", out.AdditionalFields)
	}
	// The inbound request's meta belongs to the caller; the proxy only edits a copy.
	if len(in.AdditionalFields) != 7 {
		t.Errorf("caller's meta was mutated: %#v", in.AdditionalFields)
	}
}

func TestStripHopMetaEnvelopeOnly(t *testing.T) {
	t.Parallel()

	envelopeOnly := &mcp.Meta{AdditionalFields: map[string]any{mcp.MetaKeyProtocolVersion: mcp.ProtocolVersion20260728}}
	if out := stripHopMeta(envelopeOnly); out != nil {
		t.Errorf("envelope-only meta = %#v, want nil so no empty _meta is sent", out)
	}
	if out := stripHopMeta(nil); out != nil {
		t.Errorf("nil meta = %#v, want nil", out)
	}
	progressOnly := &mcp.Meta{ProgressToken: "p1"}
	if out := stripHopMeta(progressOnly); out != progressOnly {
		t.Errorf("meta without additional fields = %#v, want it returned unchanged", out)
	}
}

// A legacy caller cannot act on input_required. Preserve mcp-go's retries
// for an empty question set, but never ask the caller on a shared session.
func TestLegacyCallerInputRequired(t *testing.T) {
	t.Parallel()

	downstream, c, _ := newListChangedDownstream(t, "streamable-http")
	downstream.AddTool(mcp.NewTool("busy"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if req.Params.RequestState == "retry" {
			return mcp.NewToolResultText("done"), nil
		}
		return server.NewInputRequestBuilder("retry").ToolResult(), nil
	})
	downstream.AddTool(mcp.NewTool("ask"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return server.NewInputRequestBuilder("question").Roots("workspace").ToolResult(), nil
	})
	var req mcp.CallToolRequest
	req.Params.Name = "busy"
	if result, err := c.callTool(t.Context(), req); err != nil || result.NeedsInput() || len(result.Content) != 1 {
		t.Fatalf("busy retry = %+v, %v", result, err)
	}
	req.Params.Name = "ask"
	if _, err := c.callTool(t.Context(), req); err == nil || !strings.Contains(err.Error(), "cannot be forwarded") {
		t.Fatalf("expected unsupported input error, got %v", err)
	}
}

func TestResourceInputRequired(t *testing.T) {
	t.Parallel()

	_, c, _ := newListChangedDownstream(t, "streamable-http")
	ctx := server.WithRequestProtocolInfo(t.Context(), &server.RequestProtocolInfo{Modern: true})
	var params mcp.MultiRoundTripParams
	attempts := 0
	_, err := forward(ctx, c, &params, func(context.Context, *client.Client) (*mcp.ReadResourceResult, error) {
		attempts++
		return server.NewInputRequestBuilder("busy").ResourceResult(), nil
	})
	if !errors.Is(err, client.ErrMaxInputRoundTripsExceeded) || attempts != 3 {
		t.Fatalf("busy read made %d attempts, err = %v", attempts, err)
	}
	_, err = forward(ctx, c, &params, func(context.Context, *client.Client) (*mcp.ReadResourceResult, error) {
		return server.NewInputRequestBuilder("question").Roots("workspace").ResourceResult(), nil
	})
	if err == nil || !strings.Contains(err.Error(), "cannot be forwarded") {
		t.Fatalf("expected unsupported input error, got %v", err)
	}
}
