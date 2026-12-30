package proxy

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tbxark/mcp-proxy/internal/config"
)

const acceptEncodingHeader = "Accept-Encoding"

// mcpHTTPHeaders returns a copy of headers that explicitly opts out of response
// compression. Some MCP servers otherwise return gzip data that reaches the JSON
// decoder without being decompressed by Go's HTTP transport.
func mcpHTTPHeaders(headers map[string]string) map[string]string {
	result := make(map[string]string, len(headers)+1)
	for key, value := range headers {
		if strings.EqualFold(key, acceptEncodingHeader) {
			continue
		}
		result[key] = value
	}
	result[acceptEncodingHeader] = "identity"
	return result
}

func sseClientOptions(conf *config.Server) []transport.ClientOption {
	options := []transport.ClientOption{client.WithHeaders(mcpHTTPHeaders(conf.Headers))}
	if conf.Timeout > 0 {
		options = append(options, transport.WithResponseTimeout(time.Duration(conf.Timeout)))
	}
	return options
}

// buildRawClient creates a fresh underlying transport from the stored config.
// It is called once at construction and again on every reconnect, so a dead
// backend (closed Obsidian, crashed stdio server) is replaced rather than
// reused.
func (c *downstream) buildRawClient(extra ...client.ClientOption) (*client.Client, error) {
	// The caller owns the input_required exchange. The shared client has
	// neither a user to ask nor handlers for answering on the user's behalf.
	extra = append(extra, client.WithManualInputRoundTrips())
	var auth transport.OAuthConfig
	if c.credentials != nil {
		var err error
		auth, err = c.credentials.TransportConfig()
		if err != nil {
			return nil, err
		}
	}
	conf := &c.conf
	switch conf.TransportType {
	case config.TransportStdio:
		envs := make([]string, 0, len(conf.Env))
		for key, value := range conf.Env {
			envs = append(envs, key+"="+value)
		}
		stdio := transport.NewStdioWithOptions(conf.Command, envs, conf.Args)
		if err := stdio.Start(context.Background()); err != nil {
			return nil, fmt.Errorf("failed to start stdio transport: %w", err)
		}
		raw := client.NewClient(stdio, extra...)
		drainStderr(c.name, raw)
		return raw, nil
	case config.TransportSSE:
		options := sseClientOptions(conf)
		if c.credentials != nil {
			options = append(options, transport.WithOAuth(auth))
		}
		sseTransport, err := transport.NewSSE(conf.URL, options...)
		if err != nil {
			return nil, fmt.Errorf("failed to create SSE transport: %w", err)
		}
		return client.NewClient(sseTransport, extra...), nil
	case config.TransportStreamableHTTP:
		// An http.Client timeout also ends subscriptions/listen. Apply the
		// request timeout to ordinary RPC contexts instead.
		options := []transport.StreamableHTTPCOption{transport.WithHTTPHeaders(mcpHTTPHeaders(conf.Headers))}
		if c.credentials != nil {
			options = append(options, transport.WithHTTPOAuth(auth))
		}
		httpTransport, err := transport.NewStreamableHTTP(conf.URL, options...)
		if err != nil {
			return nil, err
		}
		return client.NewClient(httpTransport, extra...), nil
	}
	return nil, errors.New("invalid client type")
}

// mcp-go drains the pipe into a bounded ring even without a reader.
// Only subscribe to the debug output when it will be logged.
func drainStderr(name string, mcpClient *client.Client) {
	if !slog.Default().Enabled(context.Background(), slog.LevelDebug) {
		return
	}
	stderr, ok := client.GetStderr(mcpClient)
	if !ok || stderr == nil {
		return
	}
	go func() {
		reader := bufio.NewReaderSize(stderr, 64*1024)
		for {
			// ReadLine splits long lines into bounded fragments.
			line, _, err := reader.ReadLine()
			if err != nil {
				return
			}
			slog.Debug("Downstream stderr", "client", name, "line", string(line))
		}
	}()
}

// connectTimeout bounds one establish attempt. A downstream that accepts the
// connection and then never completes initialize must not wedge a retry loop.
const connectTimeout = 30 * time.Second

// SSE Start waits for HTTP headers before the SDK's endpoint timer
// starts. Close interrupts a stalled handshake while a successful stream
// stays bound to the connection lifetime.
func (c *downstream) startTransport(ctx context.Context, raw *client.Client) error {
	if _, ok := raw.GetTransport().(*transport.SSE); !ok {
		return raw.Start(ctx)
	}
	timeout := connectTimeout
	if c.conf.Timeout > 0 {
		timeout = min(timeout, time.Duration(c.conf.Timeout))
	}
	timer := time.AfterFunc(timeout, func() { _ = raw.Close() })
	err := raw.Start(ctx)
	if !timer.Stop() {
		return fmt.Errorf("SSE handshake: %w", context.DeadlineExceeded)
	}
	return err
}

// handshake starts the long-lived transport and bounds the initialize RPC.
// The SDK can replace raw during legacy version negotiation.
func (c *downstream) handshake(ctx context.Context, raw *client.Client) (*client.Client, *mcp.InitializeResult, error) {
	if err := c.startTransport(ctx, raw); err != nil {
		return raw, nil, err
	}
	initCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	initCtx, cancelRequest := c.withRemoteTimeout(initCtx)
	defer cancelRequest()

	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = c.clientInfo
	req.Params.Capabilities.Experimental = make(map[string]any)
	return c.initialize(ctx, initCtx, raw, req)
}

// The CLI checks the handshake without mounting a route or starting probes.
func (c *downstream) initializeCLI(ctx context.Context, name, version string) error {
	req := mcp.InitializeRequest{}
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: name, Version: version}
	initCtx, cancel := c.withRequestTimeout(ctx)
	defer cancel()
	raw, _, err := c.initialize(ctx, initCtx, c.getClient(), req)
	c.mu.Lock()
	c.client = raw
	c.mu.Unlock()
	return err
}

// initialize retries with a fresh, pinned transport only when the
// downstream rejects discovery and advertises exclusively legacy versions.
func (c *downstream) initialize(ctx, initCtx context.Context, raw *client.Client, initRequest mcp.InitializeRequest) (*client.Client, *mcp.InitializeResult, error) {
	result, initErr := raw.Initialize(initCtx, initRequest)
	if initErr == nil {
		return raw, result, nil
	}
	unsupported, ok := errors.AsType[mcp.UnsupportedProtocolVersionError](initErr)
	if !ok {
		return raw, nil, initErr
	}
	pinned := mcp.NegotiateMutuallySupportedVersion(unsupported.Supported)
	if pinned == "" || mcp.IsModernProtocol(pinned) {
		return raw, nil, initErr
	}
	slog.Info("Downstream supports only legacy protocol versions, retrying the initialize handshake", "client", c.name, "version", pinned)
	c.forget(raw)
	_ = raw.Close()
	fallback, err := c.buildRawClient(client.WithProtocolVersion(pinned))
	if err != nil {
		return raw, nil, err
	}
	c.watchNotifications(fallback)
	if err := c.startTransport(ctx, fallback); err != nil {
		return fallback, nil, err
	}
	initRequest.Params.ProtocolVersion = pinned
	initResult, err := fallback.Initialize(initCtx, initRequest)
	return fallback, initResult, err
}
