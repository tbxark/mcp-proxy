package e2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// These tests cover the outbound half of the proxy: connecting to a downstream
// MCP server over sse or streamable-http. The stdio tests never reach those
// transports, and they are the ones that carry the config's `headers` and the
// Accept-Encoding workaround.
//
// The downstream runs in this process behind httptest, which is still a real
// TCP/HTTP/JSON-RPC round trip - unlike stdio, there is nothing a separate
// process would add - and it lets the test inspect what the downstream received
// and take it away mid-run.

const downstreamAPIKey = "downstream-api-key"

const remoteConfigTemplate = `{
  "mcpProxy": {
    "baseURL": "http://%[1]s",
    "addr": "%[1]s",
    "name": "integration-proxy",
    "version": "9.9.9",
    "type": "streamable-http",
    "startupGracePeriod": "` + testGracePeriod + `",
    "options": {"pingInterval": "` + testPingInterval + `"}
  },
  "mcpServers": {
    "remote": {
      "transportType": "%[2]s",
      "url": "%[3]s",
      "headers": {"X-Api-Key": "%[4]s"}
    }
  }
}`

// downstreamRecorder captures the headers the downstream server was called
// with, so the test can assert on what the proxy sent rather than on what it
// was configured to send.
type downstreamRecorder struct {
	mu       sync.Mutex
	requests []http.Header
}

func (d *downstreamRecorder) record(header http.Header) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.requests = append(d.requests, header.Clone())
}

// values returns every value seen for a header across all requests.
func (d *downstreamRecorder) values(key string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var seen []string
	for _, header := range d.requests {
		seen = append(seen, header.Get(key))
	}
	return seen
}

// newEchoMCPServer builds the minimal downstream these tests proxy to. The
// returned server can be mutated mid-run (e.g. AddTool to emit list_changed).
func newEchoMCPServer() *server.MCPServer {
	mcpServer := server.NewMCPServer("downstream", "1.0.0", server.WithToolCapabilities(true))
	mcpServer.AddTool(
		mcp.NewTool("echo", mcp.WithString("message", mcp.Required())),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			message, err := request.RequireString("message")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText("downstream:" + message), nil
		},
	)
	return mcpServer
}

// newDownstreamHandler returns the handler and route for a transport.
func newDownstreamHandler(transportType string, mcpServer *server.MCPServer) (http.Handler, string) {
	if transportType == "sse" {
		return server.NewSSEServer(mcpServer), "/sse"
	}
	return server.NewStreamableHTTPServer(mcpServer, server.WithStateLess(true)), "/mcp"
}

// serveOnAddr runs handler on a fixed address, retrying the bind briefly and
// dropping client connections before Close so a subscription stream the proxy
// holds open cannot hang the teardown.
func serveOnAddr(t *testing.T, addr string, handler http.Handler) *httptest.Server {
	t.Helper()

	deadline := time.Now().Add(5 * time.Second)
	for {
		listener, err := net.Listen("tcp", addr)
		if err == nil {
			downstream := httptest.NewUnstartedServer(handler)
			_ = downstream.Listener.Close() // replace httptest's ephemeral listener
			downstream.Listener = listener
			downstream.Start()
			// CloseClientConnections drops the proxy's subscriptions/listen
			// stream, which otherwise stays open until the proxy dies and
			// would hang Close (the downstream teardown can run first).
			t.Cleanup(func() {
				downstream.CloseClientConnections()
				downstream.Close()
			})
			return downstream
		}
		if time.Now().After(deadline) {
			t.Fatalf("listen on %s: %v", addr, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// startDownstreamMCP serves a minimal MCP server over the given transport and
// returns the URL mcp-proxy should be pointed at.
func startDownstreamMCP(t *testing.T, transportType string) (string, *downstreamRecorder, *httptest.Server) {
	t.Helper()

	handler, suffix := newDownstreamHandler(transportType, newEchoMCPServer())

	recorder := &downstreamRecorder{}
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r.Header)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(downstream.Close)

	return downstream.URL + suffix, recorder, downstream
}

func remoteConfig(t *testing.T, transportType, downstreamURL string) (string, string) {
	t.Helper()

	addr := freeAddr(t)
	return writeConfig(t, fmt.Sprintf(remoteConfigTemplate,
		addr, transportType, downstreamURL, downstreamAPIKey)), addr
}

func timedRemoteConfig(t *testing.T, transport, endpoint string) (string, string) {
	t.Helper()
	addr := freeAddr(t)
	path := writeConfig(t, fmt.Sprintf(`{
		"mcpProxy":{"addr":"%[1]s","baseURL":"http://%[1]s","name":"p","version":"1","startupGracePeriod":"100ms"},
		"mcpServers":{"remote":{"transportType":%[2]q,"url":%[3]q,"timeout":"500ms",
			"options":{"autoReconnect":true,"reconnectInterval":"100ms"}}}
	}`, addr, transport, endpoint))
	return path, addr
}

// The first SSE GET never sends response headers, so the SDK's endpoint
// timer has not started. The proxy must cancel the GET and retry by itself.
func TestSSEHandshakeTimeoutAndRetry(t *testing.T) {
	skipShort(t)
	t.Parallel()
	handler, path := newDownstreamHandler("sse", newEchoMCPServer())
	var streams atomic.Int32
	canceled := make(chan struct{})
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == path && streams.Add(1) == 1 {
			<-r.Context().Done()
			close(canceled)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { remote.CloseClientConnections(); remote.Close() })
	config, addr := timedRemoteConfig(t, "sse", remote.URL+path)
	p := launchProxy(t, config, addr)
	select {
	case <-canceled:
	case <-time.After(4 * time.Second):
		t.Fatalf("stalled SSE handshake was not canceled\n%s", p.stderr.String())
	}
	p.waitForReady(t)
	c := p.connect(t, "streamable-http", "remote")
	if got := callToolText(t, c, "echo", map[string]any{"message": "retry"}); got != "downstream:retry" || streams.Load() < 2 {
		t.Fatalf("after SSE retry: %q, %d streams", got, streams.Load())
	}
}

func TestRemoteToolTimeout(t *testing.T) {
	skipShort(t)
	t.Parallel()

	for _, transport := range []string{"sse", "streamable-http"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			s := newEchoMCPServer()
			var calls atomic.Int32
			release := make(chan struct{})
			s.AddTool(mcp.NewTool("hang"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				calls.Add(1)
				select {
				case <-ctx.Done():
				case <-release:
				}
				return mcp.NewToolResultText("late"), nil
			})
			handler, path := newDownstreamHandler(transport, s)
			remote := httptest.NewServer(handler)
			t.Cleanup(remote.Close)
			t.Cleanup(func() { close(release) })
			config, addr := timedRemoteConfig(t, transport, remote.URL+path)
			p := startProxy(t, config, addr)
			c := p.connect(t, "streamable-http", "remote")

			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			req := mcp.CallToolRequest{}
			req.Params.Name = "hang"
			_, err := c.CallTool(ctx, req)
			if ctx.Err() != nil || err == nil || (!strings.Contains(err.Error(), "deadline exceeded") && !strings.Contains(err.Error(), "timeout")) {
				t.Fatalf("expected a proxy timeout, got %v (caller context: %v)", err, ctx.Err())
			}
			if got := callToolText(t, c, "echo", map[string]any{"message": "alive"}); got != "downstream:alive" {
				t.Fatalf("echo after timeout = %q", got)
			}
			if calls.Load() != 1 {
				t.Errorf("timed-out tool reached downstream %d times, want exactly once", calls.Load())
			}
		})
	}
}

func TestRemoteServerTransports(t *testing.T) {
	skipShort(t)
	t.Parallel()

	for _, transportType := range []string{"streamable-http", "sse"} {
		t.Run(transportType, func(t *testing.T) {
			t.Parallel()

			downstreamURL, recorder, _ := startDownstreamMCP(t, transportType)
			configPath, addr := remoteConfig(t, transportType, downstreamURL)
			proxy := startProxy(t, configPath, addr)

			mcpClient := proxy.connect(t, "streamable-http", "remote")
			got := callToolText(t, mcpClient, "echo", map[string]any{"message": "hi"})
			if want := "downstream:hi"; got != want {
				t.Errorf("echo through remote server = %q, want %q", got, want)
			}

			// The configured headers have to reach the downstream, which is how
			// API keys are passed to hosted MCP servers.
			for _, value := range recorder.values("X-Api-Key") {
				if value != downstreamAPIKey {
					t.Errorf("downstream saw X-Api-Key %q, want %q", value, downstreamAPIKey)
				}
			}

			// Some MCP servers otherwise reply with gzip that mcp-go's decoder
			// cannot read, so every request must opt out of compression.
			for _, value := range recorder.values("Accept-Encoding") {
				if value != "identity" {
					t.Errorf("downstream saw Accept-Encoding %q, want %q", value, "identity")
				}
			}
		})
	}
}

// One downstream that never answers used to hold readiness at "initializing"
// forever, even though the other servers were already mounted and serving.
func TestSlowRemoteServerDoesNotBlockReadiness(t *testing.T) {
	skipShort(t)
	t.Parallel()

	// A server that accepts the connection and then says nothing, which is how
	// a wedged remote MCP server behaves.
	blocked := make(chan struct{})
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-blocked
	}))
	t.Cleanup(func() {
		close(blocked)
		hanging.Close()
	})

	goodURL, _, _ := startDownstreamMCP(t, "streamable-http")
	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "`+testGracePeriod+`"
  },
  "mcpServers": {
    "good": {"transportType":"streamable-http","url":"%[2]s"},
    "slow": {"transportType":"streamable-http","url":"%[3]s"}
  }
}`, addr, goodURL, hanging.URL))

	proxy := launchProxy(t, configPath, addr)
	proxy.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"initializing"`)
	if got := proxy.get(t, "/_healthz"); got != http.StatusOK {
		t.Fatalf("liveness during startup: %d", got)
	}
	proxy.waitForReady(t)

	mcpClient := proxy.connect(t, "streamable-http", "good")
	if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "hi"}); got != "downstream:hi" {
		t.Errorf("echo through the healthy server = %q, want %q", got, "downstream:hi")
	}

	// The slow server has no route yet, and is not reported unhealthy: it has
	// never connected, so there is nothing to route around.
	if got := proxy.get(t, "/slow/mcp"); got != http.StatusNotFound {
		t.Errorf("slow server route = %d, want 404 while it is still connecting", got)
	}
	if _, body := proxy.ready(t); strings.Contains(body, "unhealthy") {
		t.Errorf("/_readyz body = %s, want no unhealthy list for a server that never connected", body)
	}
}

// With every downstream unreachable the proxy has no routes at all, so it must
// not report ready: no client can be named as broken, but everything 404s.
func TestProxyWithNothingMountedIsNotReady(t *testing.T) {
	skipShort(t)
	t.Parallel()

	// Nothing is listening here, so the only client never connects.
	dead := freeAddr(t)
	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "`+testGracePeriod+`"
  },
  "mcpServers": {
    "gone": {"transportType":"streamable-http","url":"http://%[2]s/mcp"}
  }
}`, addr, dead))

	proxy := launchProxy(t, configPath, addr)
	body := proxy.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"unavailable"`)
	if strings.Contains(body, "unhealthy") {
		t.Errorf("/_readyz body = %s, want no unhealthy list for a server that never connected", body)
	}
}

// Without autoReconnect both transports should keep naming the lost
// downstream in readiness while liveness stays green.
func TestRemoteServerHealthDegrades(t *testing.T) {
	skipShort(t)
	t.Parallel()
	for _, transport := range []string{"sse", "streamable-http"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			url, _, downstream := startDownstreamMCP(t, transport)
			config, addr := remoteConfig(t, transport, url)
			p := startProxy(t, config, addr)
			downstream.CloseClientConnections()
			downstream.Close()
			body := p.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"degraded"`)
			if !strings.Contains(body, `"unhealthy":["remote"]`) {
				t.Errorf("missing downstream name in readiness: %s", body)
			}
			if got := p.get(t, "/_healthz"); got != http.StatusOK {
				t.Errorf("liveness changed on downstream loss: %d", got)
			}
		})
	}
}
