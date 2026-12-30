package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
)

// A downstream that answers "method not found" is alive and simply does not
// implement ping; only a broken connection may mark a client unhealthy.
func TestIsTransportFailure(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "transport closed", err: transport.NewError(errors.New("transport closed")), want: true},
		{name: "wrapped transport error", err: fmt.Errorf("ping: %w", transport.NewError(errors.New("eof"))), want: true},
		{name: "ping unsupported", err: mcp.ErrMethodNotFound, want: false},
		{name: "plain error", err: errors.New("boom"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isTransportFailure(tt.err); got != tt.want {
				t.Errorf("isTransportFailure(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestShouldLogRepeatedFailure(t *testing.T) {
	t.Parallel()
	logged := 0
	for i := 1; i <= 100; i++ {
		if shouldLogRepeatedFailure(i) {
			logged++
		}
	}
	// 1..threshold, then every repeatedFailureLogEvery-th.
	want := pingFailureThreshold + 100/repeatedFailureLogEvery
	if logged != want {
		t.Errorf("logged %d of 100 failures, want %d", logged, want)
	}
}

func TestModernProbeOnlyReadsFirstPage(t *testing.T) {
	t.Parallel()
	var pages atomic.Int32
	hooks := &server.Hooks{}
	hooks.AddBeforeAny(func(_ context.Context, _ any, method mcp.MCPMethod, _ any) {
		if method == mcp.MethodToolsList {
			pages.Add(1)
		}
	})
	downstream := server.NewMCPServer("paged", "1", server.WithPaginationLimit(1), server.WithHooks(hooks))
	for _, name := range []string{"alpha", "beta"} {
		downstream.AddTool(mcp.NewTool(name), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
	}
	remote := httptest.NewServer(server.NewStreamableHTTPServer(downstream))
	t.Cleanup(remote.Close)
	c, err := newDownstream("paged", &config.Server{URL: remote.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	proxy := newProxyServerForTest(t)
	if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxy); err != nil {
		t.Fatal(err)
	}
	if got := serverToolNames(t, proxy); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("mounted tools = %v, want both pages", got)
	}
	pages.Store(0)
	if err := c.probe(t.Context(), c.getClient()); err != nil {
		t.Fatal(err)
	}
	if got := pages.Load(); got != 1 {
		t.Fatalf("probe fetched %d pages, want 1", got)
	}
}
