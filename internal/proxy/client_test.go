package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// Regression for a Client built without Options: newDownstream permits a nil
// Options, and the keepalive task used to dereference it directly, panicking as
// soon as such a client connected. The option accessors are nil-safe, so a
// successful connection must stay up.
func TestNilOptionsClientDoesNotPanicOnConnect(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	ctx := t.Context()
	if err := mcpClient.addToMCPServer(ctx, mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer with nil Options: %v", err)
	}

	// Let the keepalive task run a tick; a nil dereference there crashes the
	// process rather than this goroutine.
	time.Sleep(100 * time.Millisecond)
}

// The reconnect log and the -doctor live column are further sinks for a
// transport error, which embeds the credentialed downstream URL.
func TestURLRedactionCoversReconnectAndDoctorSinks(t *testing.T) {
	t.Parallel()

	urlErr := func() error {
		return &url.Error{Op: "Post", URL: "https://mcp.example.com/mcp?key=SINK_SECRET", Err: errors.New("refused")}
	}

	// Reconnect path: the error that reaches the log must be redacted.
	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url + "?key=SINK_SECRET",
		Options:       &config.Options{},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()
	if err := mcpClient.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, newProxyServerForTest(t)); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	downstream.close()
	reconnectErr := mcpClient.connect(t.Context(), mcpClient.getClient())
	if reconnectErr == nil {
		t.Fatal("expected the reconnect to fail after the downstream closed")
	}
	if strings.Contains(redact.Error(reconnectErr).Error(), "SINK_SECRET") {
		t.Error("the reconnect error still carries the URL query credential into the log")
	}

	// Doctor path: liveFailureMessage is printed to the report.
	if message := liveFailureMessage("test", urlErr()); strings.Contains(message, "SINK_SECRET") {
		t.Errorf("-doctor live column disclosed the URL query credential: %s", message)
	}
	if message := liveFailureMessage("test", urlErr()); !strings.Contains(message, "mcp.example.com") {
		t.Errorf("-doctor message lost the diagnostic host: %s", message)
	}
}

func initializeInstructions(t *testing.T, s *server.MCPServer) string {
	t.Helper()
	msg := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	raw, err := json.Marshal(s.HandleMessage(context.Background(), msg))
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Result struct {
			Instructions string `json:"instructions"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out.Result.Instructions
}

func TestForwardInstructionsFromBackend(t *testing.T) {
	s := server.NewMCPServer("beis", "1.0.0")
	forwardInstructions(s, &mcp.InitializeResult{Instructions: "BEIS house lessons: ..."})
	if got := initializeInstructions(t, s); got != "BEIS house lessons: ..." {
		t.Fatalf("instructions = %q", got)
	}
}

func TestForwardInstructionsIgnoresEmptyAndNil(t *testing.T) {
	s := server.NewMCPServer("beis", "1.0.0", server.WithInstructions("keep"))
	forwardInstructions(s, nil)
	forwardInstructions(s, &mcp.InitializeResult{})
	if got := initializeInstructions(t, s); got != "keep" {
		t.Fatalf("instructions = %q", got)
	}
}

// lifecycleOptions probes fast and self-heals, which is the production shape
// (mcpProxy.options.autoReconnect=true) that exposed the leak.
func lifecycleOptions() *config.Options {
	o := &config.Options{
		PingInterval:      config.Duration(20 * time.Millisecond),
		ReconnectInterval: config.Duration(20 * time.Millisecond),
	}
	o.AutoReconnect.Set(true)
	return o
}

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	if ch == nil {
		t.Fatalf("%s: channel is nil", what)
	}
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("%s did not end", what)
	}
}

// Regression: a closed client's keepalive loop kept running for as long as the
// context it was started with, which for boot-time servers is the proxy's own.
// In production a route removed or replaced by a hot reload kept logging
// "MCP health probe failed ... transport closed" and "Failed to reconnect
// downstream ... client is closed" every pingInterval, forever.
func TestCloseStopsKeepaliveLoopWhileParentContextLives(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")

	mcpClient, err := newDownstream("lifecycle", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
		Options:       lifecycleOptions(),
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}

	// The parent context stays alive for the whole test, like the proxy's.
	if err := mcpClient.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, newProxyServerForTest(t)); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	if err := mcpClient.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitClosed(t, mcpClient.pingDone, "keepalive loop of a closed client")
}

func TestCloseCancelsReconnectDuringDiscovery(t *testing.T) {
	t.Parallel()
	remote := newRawDownstream(t)
	remote.setTools("alpha")
	c, err := newDownstream("test", &config.Server{URL: remote.url})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, newProxyServerForTest(t)); err != nil {
		t.Fatal(err)
	}

	original := c.getClient()
	listing := remote.blockToolsList()
	done := make(chan error, 1)
	go func() { done <- c.connect(c.lifeCtx, original) }()
	waitClosed(t, listing, "waiting for reconnect discovery")
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("reconnect succeeded after Close")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Close left the reconnect blocked in tools/list")
	}
	if got := c.getClient(); got != nil && got != original {
		t.Fatal("a replacement transport was published after Close")
	}
	waitClosed(t, c.pingDone, "keepalive")
	if err := c.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}
}
