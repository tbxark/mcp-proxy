package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
)

// waitForTools polls the proxy-side tool list until it equals want or ~5s
// pass; a list_changed notification refreshes asynchronously, so the update
// cannot be observed synchronously.
func waitForTools(t *testing.T, mcpServer *server.MCPServer, want []string) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := serverToolNames(t, mcpServer)
		if slices.Equal(got, want) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("tools = %v after 5s, want %v", got, want)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// newListChangedDownstream builds an in-process mcp-go downstream that
// advertises tools and prompts listChanged but NOT resources listChanged, on
// the given transport, plus a connected proxy client + proxy server pair.
func newListChangedDownstream(t *testing.T, transportType string, extraOpts ...server.ServerOption) (*server.MCPServer, *downstream, *server.MCPServer) {
	t.Helper()

	opts := append([]server.ServerOption{
		server.WithToolCapabilities(true),
		server.WithPromptCapabilities(true),
		server.WithResourceCapabilities(true, false),
	}, extraOpts...)
	downstream := server.NewMCPServer("downstream", "1.0.0", opts...)
	downstream.AddTool(mcp.NewTool("alpha"),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("a"), nil
		})

	conf := &config.Server{Options: &config.Options{}}
	var httpServer *httptest.Server
	if transportType == "sse" {
		conf.TransportType = config.TransportSSE
		httpServer = httptest.NewServer(server.NewSSEServer(downstream))
		conf.URL = httpServer.URL + "/sse"
	} else {
		conf.TransportType = config.TransportStreamableHTTP
		httpServer = httptest.NewServer(server.NewStreamableHTTPServer(downstream))
		conf.URL = httpServer.URL + "/mcp"
	}
	t.Cleanup(httpServer.Close)

	mcpClient, err := newDownstream("test", conf)
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	t.Cleanup(func() { _ = mcpClient.Close() })

	proxyServer := newProxyServerForTest(t)
	if err := mcpClient.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	if got := serverToolNames(t, proxyServer); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("initial tools = %v, want [alpha]", got)
	}
	return downstream, mcpClient, proxyServer
}

// A downstream's own list_changed notification must refresh the proxy catalog
// end to end: over SSE the event stream carries it, and over streamable-http a
// modern connection receives it on the subscriptions/listen stream the proxy
// opted in to (mcp-go has broadcast to modern sessions since v1.2.0).
func TestListChangedRefreshesCatalog(t *testing.T) {
	t.Parallel()

	for _, transportType := range []string{"sse", "streamable-http"} {
		t.Run(transportType, func(t *testing.T) {
			downstream, _, proxyServer := newListChangedDownstream(t, transportType)

			downstream.AddTool(mcp.NewTool("beta"),
				func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText("b"), nil
				})
			waitForTools(t, proxyServer, []string{"alpha", "beta"})
		})
	}
}

// On a modern (2026-07-28) connection the proxy opts in to list_changed via
// subscriptions/listen, intersected with the capabilities the downstream
// advertised: tools and prompts here, not resources.
func TestModernDownstreamOptsIntoListChanged(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var filters []mcp.SubscriptionFilter
	hooks := &server.Hooks{}
	hooks.AddBeforeAny(func(ctx context.Context, id any, method mcp.MCPMethod, message any) {
		if method != mcp.MethodSubscriptionsListen {
			return
		}
		request, ok := message.(*mcp.SubscriptionsListenRequest)
		if !ok {
			return
		}
		mu.Lock()
		filters = append(filters, request.Params.Notifications)
		mu.Unlock()
	})

	_, _, _ = newListChangedDownstream(t, "streamable-http", server.WithHooks(hooks))

	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		got := slices.Clone(filters)
		mu.Unlock()
		if len(got) > 0 {
			filter := got[len(got)-1]
			if !filter.ToolsListChanged || !filter.PromptsListChanged ||
				filter.ResourcesListChanged || len(filter.ResourceSubscriptions) > 0 {
				t.Fatalf("subscriptions/listen filter = %+v, want only tools+prompts list_changed", filter)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("downstream received no subscriptions/listen within 5s")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// On a modern streamable-http connection the downstream's list_changed must
// refresh the proxy catalog; the notification a compliant downstream would
// push is injected here to exercise the dispatch path directly. Real delivery
// over subscriptions/listen is covered by TestListChangedRefreshesCatalog.
func TestListChangedNotificationRefreshesCatalog(t *testing.T) {
	t.Parallel()

	downstream, mcpClient, proxyServer := newListChangedDownstream(t, "streamable-http")

	downstream.AddTool(mcp.NewTool("beta"),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("b"), nil
		})
	mcpClient.queueRefresh(mcpClient.getClient(), mcp.MethodNotificationToolsListChanged)
	waitForTools(t, proxyServer, []string{"alpha", "beta"})
}

// A notification arriving on a transport that is no longer the live one (e.g.
// a retired connection draining in-flight requests) must not refresh.
func TestListChangedOnNonLiveClientIsIgnored(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	listCalls := 0
	hooks := &server.Hooks{}
	hooks.AddBeforeAny(func(ctx context.Context, id any, method mcp.MCPMethod, message any) {
		if method == mcp.MethodToolsList {
			mu.Lock()
			listCalls++
			mu.Unlock()
		}
	})
	toolsListCalls := func() int {
		mu.Lock()
		defer mu.Unlock()
		return listCalls
	}
	downstream := server.NewMCPServer("downstream", "1.0.0",
		server.WithToolCapabilities(true), server.WithHooks(hooks))
	downstream.AddTool(mcp.NewTool("alpha"),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("a"), nil
		})
	httpServer := httptest.NewServer(server.NewStreamableHTTPServer(downstream))
	t.Cleanup(httpServer.Close)

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           httpServer.URL + "/mcp",
		Options:       &config.Options{},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	if err := mcpClient.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}

	other, err := mcpClient.buildRawClient()
	if err != nil {
		t.Fatalf("buildRawClient: %v", err)
	}
	defer func() { _ = other.Close() }()

	// A notification attributed to the non-live transport must be dropped
	// before it can trigger a re-list at all.
	before := toolsListCalls()
	mcpClient.queueRefresh(other, mcp.MethodNotificationToolsListChanged)
	time.Sleep(300 * time.Millisecond)
	if got := toolsListCalls(); got != before {
		t.Fatalf("stale notification triggered %d tools/list call(s)", got-before)
	}
	// Sanity: a notification on the live transport does trigger a re-list.
	mcpClient.queueRefresh(mcpClient.getClient(), mcp.MethodNotificationToolsListChanged)
	deadline := time.Now().Add(5 * time.Second)
	for toolsListCalls() == before {
		if time.Now().After(deadline) {
			t.Fatal("live notification did not re-list tools within 5s")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestCatalogSubscriptionOutlivesRequestTimeout(t *testing.T) {
	t.Parallel()
	downstream := server.NewMCPServer("live", "1", server.WithToolCapabilities(true))
	remote := httptest.NewServer(server.NewStreamableHTTPServer(downstream))
	t.Cleanup(remote.Close)
	const timeout = 250 * time.Millisecond
	c, err := newDownstream("test", &config.Server{URL: remote.URL, Timeout: config.Duration(timeout)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	proxy := newProxyServerForTest(t)
	if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxy); err != nil {
		t.Fatal(err)
	}
	// Wait past the configured deadline before sending the first notification.
	time.Sleep(2 * timeout)
	downstream.AddTool(mcp.NewTool("later"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	waitForTools(t, proxy, []string{"later"})
}

func TestCatalogSubscriptionRecoversWithoutReconnect(t *testing.T) {
	t.Parallel()
	downstream := server.NewMCPServer("live", "1", server.WithToolCapabilities(true))
	handler := server.NewStreamableHTTPServer(downstream)
	var listens atomic.Int32
	first := make(chan struct{})
	drop := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			var req struct{ Method mcp.MCPMethod }
			if json.Unmarshal(body, &req) == nil && req.Method == mcp.MethodSubscriptionsListen && listens.Add(1) == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_ = http.NewResponseController(w).Flush()
				close(first)
				select {
				case <-drop:
				case <-r.Context().Done():
				}
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(remote.Close)
	c, err := newDownstream("test", &config.Server{URL: remote.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	proxy := newProxyServerForTest(t)
	if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxy); err != nil {
		t.Fatal(err)
	}
	raw := c.getClient()
	select {
	case <-first:
	case <-time.After(3 * time.Second):
		t.Fatal("missing initial subscription")
	}
	add := func(name string) {
		downstream.AddTool(mcp.NewTool(name), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("ok"), nil
		})
	}
	add("missed")
	close(drop)
	if err := c.probe(t.Context(), raw); err != nil {
		t.Fatalf("ordinary request failed: %v", err)
	}
	waitForTools(t, proxy, []string{"missed"})
	add("later")
	waitForTools(t, proxy, []string{"later", "missed"})
	if c.getClient() != raw || listens.Load() != 2 {
		t.Fatalf("wanted one replacement subscription on the original client, got %d streams", listens.Load())
	}
}
