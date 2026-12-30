package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// A call that never completes must time out without wedging the pipe.
func TestStdioToolCallIsBounded(t *testing.T) {
	skipShort(t)
	t.Parallel()

	configPath, addr := stdioConfig(t, "streamable-http")
	proxy := startProxy(t, configPath, addr)
	mcpClient := proxy.connect(t, "streamable-http", "fixture")

	// A tool call that never gets answered downstream must still return to the
	// caller. Without a stdio deadline this blocks until the context expires,
	// so the assertion is that it comes back well before that.
	callCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	req := mcp.CallToolRequest{}
	req.Params.Name = "hang"

	start := time.Now()
	_, err := mcpClient.CallTool(callCtx, req)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("CallTool(hang) succeeded, want an error: the downstream never answers")
	}
	if elapsed < 2*time.Second || elapsed > 10*time.Second {
		t.Errorf("CallTool(hang) took %v, want close to the configured %s", elapsed, testStdioTimeout)
	}

	// Listing would only hit the proxy's cache. Require a downstream response.
	if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "alive"}); got != "alive" {
		t.Fatalf("echo after timeout = %q", got)
	}
}
