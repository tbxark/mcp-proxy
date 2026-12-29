package e2e

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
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

// newDownstreamHandler builds the minimal echo MCP server these tests proxy to,
// returning the handler and the route suffix its transport expects.
func newDownstreamHandler(transportType string) (http.Handler, string) {
	mcpServer := newEchoMCPServer()
	if transportType == "sse" {
		return server.NewSSEServer(mcpServer), "/sse"
	}
	return server.NewStreamableHTTPServer(mcpServer, server.WithStateLess(true)), "/mcp"
}

// startDownstreamOnAddr serves the standard echo downstream on a fixed address,
// so a test can take it away and put a replacement back on the same port. The
// bind is retried briefly: a listener closed moments ago may not be released
// yet, and the test only rebinds to prove the proxy recovered.
func startDownstreamOnAddr(t *testing.T, addr, transportType string) *httptest.Server {
	t.Helper()

	handler, _ := newDownstreamHandler(transportType)
	return serveOnAddr(t, addr, handler)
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

	handler, suffix := newDownstreamHandler(transportType)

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

// A caller on protocol version 2026-07-28 puts its connection state in each
// request's _meta. The proxy's own connection to a downstream can be on an
// older version, and a strict downstream rejects a body envelope that names a
// different version from its MCP-Protocol-Version header. mcp-go's streamable
// HTTP server is strict, so restricting it to the legacy versions reproduces
// what hosted servers such as Linear do.
func TestModernCallerThroughLegacyDownstream(t *testing.T) {
	skipShort(t)
	t.Parallel()

	var (
		mu       sync.Mutex
		seenMeta []*mcp.Meta
	)
	mcpServer := server.NewMCPServer("downstream", "1.0.0",
		server.WithToolCapabilities(true),
		server.WithPromptCapabilities(true),
		server.WithResourceCapabilities(false, false),
	)
	record := func(meta *mcp.Meta) {
		mu.Lock()
		defer mu.Unlock()
		seenMeta = append(seenMeta, meta)
	}
	mcpServer.AddTool(
		mcp.NewTool("echo", mcp.WithString("message", mcp.Required())),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			record(request.Params.Meta)
			return mcp.NewToolResultText("downstream:" + request.GetString("message", "")), nil
		},
	)
	mcpServer.AddPrompt(mcp.NewPrompt("greeting"),
		func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			record(request.Params.Meta)
			return mcp.NewGetPromptResult("greeting", []mcp.PromptMessage{
				mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent("hello")),
			}), nil
		},
	)
	mcpServer.AddResource(mcp.NewResource("test://note", "note"),
		func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			record(request.Params.Meta)
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: "test://note", Text: "note"}}, nil
		},
	)
	handler := server.NewStreamableHTTPServer(mcpServer,
		server.WithStreamableHTTPProtocolVersions(mcp.LegacyProtocolVersions()...))
	recorder := &downstreamRecorder{}
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		recorder.record(r.Header)
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(downstream.Close)

	configPath, addr := remoteConfig(t, "streamable-http", downstream.URL+"/mcp")
	proxy := startProxy(t, configPath, addr)
	mcpClient := proxy.connect(t, "streamable-http", "remote")
	if got := mcpClient.ProtocolVersion(); got != mcp.ProtocolVersion20260728 {
		t.Fatalf("caller negotiated %q with the proxy, want %q", got, mcp.ProtocolVersion20260728)
	}
	// The proxy probed server/discover on 2026-07-28 while connecting, so only
	// the requests from here on show which version the connection settled on.
	connectRequests := len(recorder.values(mcp.HeaderProtocolVersion))

	ctx := testContext(t)
	if result, err := callTool(t, mcpClient, "echo", map[string]any{"message": "hi"}); err != nil {
		t.Errorf("call tool through a legacy downstream: %v", err)
	} else if got := resultText(t, result); got != "downstream:hi" {
		t.Errorf("echo through a legacy downstream = %q, want %q", got, "downstream:hi")
	}
	promptRequest := mcp.GetPromptRequest{}
	promptRequest.Params.Name = "greeting"
	if _, err := mcpClient.GetPrompt(ctx, promptRequest); err != nil {
		t.Errorf("get prompt through a legacy downstream: %v", err)
	}
	resourceRequest := mcp.ReadResourceRequest{}
	resourceRequest.Params.URI = "test://note"
	if _, err := mcpClient.ReadResource(ctx, resourceRequest); err != nil {
		t.Errorf("read resource through a legacy downstream: %v", err)
	}

	versions := recorder.values(mcp.HeaderProtocolVersion)
	if len(versions) <= connectRequests {
		t.Fatal("the downstream received no requests from the calls")
	}
	for _, version := range versions[connectRequests:] {
		if version == "" || mcp.IsModernProtocol(version) {
			t.Fatalf("proxy called the downstream with protocol version %q, want a legacy connection", version)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if len(seenMeta) != 3 {
		t.Fatalf("downstream handled %d requests, want 3", len(seenMeta))
	}
	for _, meta := range seenMeta {
		if version := meta.ProtocolVersion(); version != "" {
			t.Errorf("downstream saw the caller's protocol version %q in _meta", version)
		}
		if info := meta.ClientInfo(); info != nil {
			t.Errorf("downstream saw the caller's clientInfo %#v in _meta", info)
		}
	}
}

func TestModernInputRequired(t *testing.T) {
	skipShort(t)
	t.Parallel()

	s := newEchoMCPServer()
	s.AddTool(mcp.NewTool("confirm"), func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		caps := req.Params.Meta.ClientCapabilities()
		if caps == nil || caps.Elicitation == nil {
			return mcp.NewToolResultText("no elicitation"), nil
		}
		if answer := server.ElicitationResponse(req.Params.InputResponses, "confirm"); answer != nil {
			return mcp.NewToolResultText(req.Params.RequestState + "/" + string(answer.Action)), nil
		}
		return server.NewInputRequestBuilder("opaque").Elicit("confirm", mcp.ElicitationParams{
			Message: "Continue?", RequestedSchema: map[string]any{"type": "object", "properties": map[string]any{}},
		}).ToolResult(), nil
	})
	s.AddPrompt(mcp.NewPrompt("choose"), func(ctx context.Context, req mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		if caps := req.Params.Meta.ClientCapabilities(); caps == nil || caps.Sampling == nil {
			return nil, fmt.Errorf("missing sampling capability")
		}
		return server.NewInputRequestBuilder("prompt").Sample("choice", mcp.CreateMessageParams{MaxTokens: 8}).PromptResult(), nil
	})
	downstream := serveOnAddr(t, freeAddr(t), server.NewStreamableHTTPServer(s, server.WithStateLess(true)))
	config, addr := remoteConfig(t, "streamable-http", downstream.URL+"/mcp")
	p := startProxy(t, config, addr)
	conn, err := transport.NewStreamableHTTP(p.baseURL + "/remote/mcp")
	if err != nil {
		t.Fatal(err)
	}
	c := client.NewClient(conn, client.WithManualInputRoundTrips())
	t.Cleanup(func() { _ = c.Close() })
	ctx := testContext(t)
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Initialize(ctx, mcp.InitializeRequest{}); err != nil {
		t.Fatal(err)
	}
	capable := client.WithRequestClientCapabilities(ctx, mcp.ClientCapabilities{
		Elicitation: &mcp.ElicitationCapability{}, Sampling: &mcp.SamplingCapability{},
	})
	var req mcp.CallToolRequest
	req.Params.Name = "confirm"
	first, err := c.CallTool(capable, req)
	if err != nil || !first.NeedsInput() || first.RequestState != "opaque" || first.InputRequests["confirm"].Method != mcp.MethodElicitationCreate {
		t.Fatalf("expected original input request, got %+v, %v", first, err)
	}
	// Another request on the same connection declares no capabilities.
	if got := callToolText(t, c, "confirm", nil); got != "no elicitation" {
		t.Fatalf("capabilities leaked between requests: %q", got)
	}
	req.Params.RequestState = first.RequestState
	req.Params.InputResponses = mcp.InputResponses{"confirm": mcp.NewElicitationInputResponse(mcp.ElicitationResult{
		ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionDecline},
	})}
	final, err := c.CallTool(capable, req)
	if err != nil || resultText(t, final) != "opaque/decline" {
		t.Fatalf("expected downstream to receive the answer and state, got %+v, %v", final, err)
	}
	var prompt mcp.GetPromptRequest
	prompt.Params.Name = "choose"
	result, err := c.GetPrompt(capable, prompt)
	if err != nil || !result.NeedsInput() || result.RequestState != "prompt" || result.InputRequests["choice"].Method != mcp.MethodSamplingCreateMessage {
		t.Fatalf("expected prompt input request, got %+v, %v", result, err)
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
	t.Cleanup(func() { close(blocked) })
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-blocked
	}))
	t.Cleanup(hanging.CloseClientConnections)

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

	// startProxy only returns once /_readyz is 200, which is the assertion: the
	// slow server is still connecting and no longer blocks it.
	proxy := startProxy(t, configPath, addr)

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

// A remote downstream that goes away has to show up in readiness the same way a
// dead stdio subprocess does.
func TestRemoteServerHealthDegrades(t *testing.T) {
	skipShort(t)
	t.Parallel()

	downstreamURL, _, downstream := startDownstreamMCP(t, "streamable-http")
	configPath, addr := remoteConfig(t, "streamable-http", downstreamURL)
	proxy := startProxy(t, configPath, addr)

	if code, body := proxy.ready(t); code != http.StatusOK {
		t.Fatalf("/_readyz = %d %s while the downstream is healthy", code, body)
	}

	// CloseClientConnections first so in-flight keepalives fail immediately
	// rather than hanging on a half-open socket.
	downstream.CloseClientConnections()
	downstream.Close()

	body := proxy.waitForReadyState(t, http.StatusServiceUnavailable)
	if !strings.Contains(body, `"unhealthy":["remote"]`) {
		t.Errorf("/_readyz body = %s, want the remote server named", body)
	}
}

// The keepalive probe has two eras: a modern connection is probed with a real
// tools/list because 2026-07-28 removed ping, while a legacy connection is
// still pinged. SSE has no server/discover, so the proxy settles that
// connection on the legacy handshake - the ping branch the streamable-http
// degradation test above cannot reach.
func TestSSERemoteServerHealthDegrades(t *testing.T) {
	skipShort(t)
	t.Parallel()

	downstreamURL, _, downstream := startDownstreamMCP(t, "sse")
	configPath, addr := remoteConfig(t, "sse", downstreamURL)
	proxy := startProxy(t, configPath, addr)

	if code, body := proxy.ready(t); code != http.StatusOK {
		t.Fatalf("/_readyz = %d %s while the SSE downstream is healthy", code, body)
	}

	// CloseClientConnections first so in-flight keepalives fail immediately
	// rather than hanging on a half-open socket.
	downstream.CloseClientConnections()
	downstream.Close()

	body := proxy.waitForReadyState(t, http.StatusServiceUnavailable)
	if !strings.Contains(body, `"unhealthy":["remote"]`) {
		t.Errorf("/_readyz body = %s, want the remote server named", body)
	}
}

// autoReconnectConfig points the proxy at a downstream URL with the given
// per-server options, so a test can toggle autoReconnect without a template.
func autoReconnectConfig(t *testing.T, downstreamURL string, extraOptions string) (string, string) {
	t.Helper()

	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "`+testGracePeriod+`",
    "options": {"pingInterval": "`+testPingInterval+`"}
  },
  "mcpServers": {
    "remote": {
      "transportType": "streamable-http",
      "url": "%[2]s",
      "options": %[3]s
    }
  }
}`, addr, downstreamURL, extraOptions))
	return configPath, addr
}

// A backend that is down when the proxy starts must be mounted once it appears,
// instead of 404ing until the whole proxy is restarted. The route is published
// only after a successful connection, so autoReconnect keeps trying in the
// background until then.
func TestAutoReconnectMountsBackendThatStartsLater(t *testing.T) {
	skipShort(t)
	t.Parallel()

	// The downstream address is known up front but nothing is listening yet.
	downstreamAddr := freeAddr(t)
	downstreamURL := "http://" + downstreamAddr + "/mcp"
	configPath, addr := autoReconnectConfig(t, downstreamURL,
		`{"autoReconnect": true, "reconnectInterval": "100ms"}`)

	proxy := launchProxy(t, configPath, addr)

	// Nothing has connected, so the proxy reports that it has no routes and the
	// endpoint 404s - the state the retry exists to escape.
	proxy.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"unavailable"`)
	if got := proxy.get(t, "/remote/mcp"); got != http.StatusNotFound {
		t.Errorf("route before the backend exists = %d, want 404", got)
	}

	// Bring the backend up on the address the proxy is already retrying.
	startDownstreamOnAddr(t, downstreamAddr, "streamable-http")

	// The retry connects and mounts the route, which flips readiness to 200 and
	// makes the endpoint serve traffic.
	proxy.waitForReady(t)
	mcpClient := proxy.connect(t, "streamable-http", "remote")
	if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "late"}); got != "downstream:late" {
		t.Errorf("echo after late connect = %q, want %q", got, "downstream:late")
	}
}

// A backend that drops after connecting has to be rebuilt in place, so the
// endpoint keeps serving from the same route instead of staying degraded until
// a restart.
func TestAutoReconnectRebuildsDroppedBackend(t *testing.T) {
	skipShort(t)
	t.Parallel()

	downstreamAddr := freeAddr(t)
	downstreamURL := "http://" + downstreamAddr + "/mcp"
	configPath, addr := autoReconnectConfig(t, downstreamURL,
		`{"autoReconnect": true, "reconnectInterval": "100ms"}`)

	downstream := startDownstreamOnAddr(t, downstreamAddr, "streamable-http")
	proxy := startProxy(t, configPath, addr)

	mcpClient := proxy.connect(t, "streamable-http", "remote")
	if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "before"}); got != "downstream:before" {
		t.Fatalf("echo before the drop = %q, want %q", got, "downstream:before")
	}

	// Kill the backend, then take its place on the same address. The proxy
	// retries on the configured interval, so the route recovers on its own.
	downstream.CloseClientConnections()
	downstream.Close()
	downstream = startDownstreamOnAddr(t, downstreamAddr, "streamable-http")
	defer downstream.Close()

	proxy.waitForReady(t)
	reconnected := proxy.connect(t, "streamable-http", "remote")
	if got := callToolText(t, reconnected, "echo", map[string]any{"message": "after"}); got != "downstream:after" {
		t.Errorf("echo after reconnect = %q, want %q", got, "downstream:after")
	}
}

// A backend that is retried while down must not emit an ERROR per attempt: an
// unreachable backend is the expected state the retry exists for, and a false
// ERROR on every tick would fire alerting and bury real failures.
func TestAutoReconnectRetriesWithoutErrorLogging(t *testing.T) {
	skipShort(t)
	t.Parallel()

	// Nothing listens here, so every attempt fails and is retried.
	dead := freeAddr(t)
	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "1s",
    "options": {"pingInterval": "`+testPingInterval+`"}
  },
  "mcpServers": {
    "remote": {
      "transportType": "streamable-http",
      "url": "http://%[2]s/mcp",
      "options": {"autoReconnect": true, "reconnectInterval": "100ms"}
    }
  }
}`, addr, dead))

	proxy := launchProxy(t, configPath, addr)

	// Wait for the proxy to be serving, then let it fail and retry several times.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if code, _ := proxy.ready(t); code != 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(1 * time.Second)

	logs := proxy.stderr.String()
	retries := strings.Count(logs, "Retrying connection")
	startErrors := strings.Count(logs, "Failed to start client")
	if retries == 0 {
		t.Fatalf("expected at least one retry, got none\n%s", logs)
	}
	if startErrors != 0 {
		t.Errorf("retrying a down backend logged %d \"Failed to start client\" ERROR(s), want 0\n%s", startErrors, logs)
	}
}

// A server that opted out of autoReconnect and is down at startup is a terminal
// failure, so it must still be logged as an error exactly once.
func TestAutoReconnectOffStillLogsStartupError(t *testing.T) {
	skipShort(t)
	t.Parallel()

	dead := freeAddr(t)
	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "1s"
  },
  "mcpServers": {
    "remote": {"transportType": "streamable-http", "url": "http://%[2]s/mcp"}
  }
}`, addr, dead))

	proxy := launchProxy(t, configPath, addr)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if code, _ := proxy.ready(t); code != 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)

	logs := proxy.stderr.String()
	if !strings.Contains(logs, "Failed to start client") {
		t.Errorf("a terminal startup failure was not logged as an error\n%s", logs)
	}
	if strings.Contains(logs, "Retrying connection") {
		t.Errorf("autoReconnect is off, so nothing should be retried\n%s", logs)
	}
}

// A downstream that requires interactive OAuth can never connect on its own, so
// autoReconnect must stop retrying it and say so once, rather than hammering the
// provider every interval forever. The proxy acts as an OAuth client here, so a
// 401 with a resource_metadata challenge surfaces as an OAuth authorization
// error (surfaced through oauthAwareError).
func TestAutoReconnectStopsOnPermanentAuthError(t *testing.T) {
	skipShort(t)
	t.Parallel()

	var metadataURL string
	secured := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q", metadataURL))
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(secured.Close)
	metadataURL = secured.URL + "/.well-known/oauth-protected-resource"

	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "1s"
  },
  "mcpServers": {
    "secured": {
      "transportType": "streamable-http",
      "url": "%[2]s/mcp",
      "oauth": {"clientId": "x", "clientSecret": "y"},
      "options": {"autoReconnect": true, "reconnectInterval": "100ms"}
    }
  }
}`, addr, secured.URL))

	proxy := launchProxy(t, configPath, addr)

	// Wait for the proxy to be serving, then give the loop several intervals to
	// prove it did not retry.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if code, _ := proxy.ready(t); code != 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(1 * time.Second)

	logs := proxy.stderr.String()
	if got := strings.Count(logs, "cannot connect without intervention"); got != 1 {
		t.Errorf("intervention notice logged %d times, want exactly 1\n%s", got, logs)
	}
	if got := strings.Count(logs, "Retrying connection"); got != 0 {
		t.Errorf("a permanent auth failure was retried %d times, want 0\n%s", got, logs)
	}
	if !strings.Contains(logs, "mcp-proxy -authorize") {
		t.Errorf("the failure did not carry the actionable authorize hint\n%s", logs)
	}
}

// A stateful streamable-http downstream loses its session when it restarts:
// the rebuilt server does not know the session id it handed out before. The
// forwarded call must trigger the session-loss recovery (with autoReconnect)
// and come back with a result, not a permanent transport error.
func TestStatefulDownstreamRestartKeepsRoute(t *testing.T) {
	skipShort(t)
	t.Parallel()

	downstreamAddr := freeAddr(t)
	downstreamURL := "http://" + downstreamAddr + "/mcp"
	configPath, addr := autoReconnectConfig(t, downstreamURL,
		`{"autoReconnect": true, "reconnectInterval": "100ms"}`)

	stateful := func() *httptest.Server {
		return serveOnAddr(t, downstreamAddr,
			server.NewStreamableHTTPServer(newEchoMCPServer()))
	}
	downstream := stateful()
	proxy := startProxy(t, configPath, addr)

	mcpClient := proxy.connect(t, "streamable-http", "remote")
	if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "before"}); got != "downstream:before" {
		t.Fatalf("echo before the restart = %q, want %q", got, "downstream:before")
	}

	// Restart on the same address: the new server instance has never seen the
	// session id the proxy's client still presents.
	downstream.CloseClientConnections()
	downstream.Close()
	downstream = stateful()
	defer downstream.Close()

	ctx := testContext(t)
	request := mcp.CallToolRequest{}
	request.Params.Name = "echo"
	request.Params.Arguments = map[string]any{"message": "after"}
	deadline := time.Now().Add(10 * time.Second)
	for {
		result, err := mcpClient.CallTool(ctx, request)
		if err == nil && !result.IsError {
			if got := resultText(t, result); got == "downstream:after" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("calls through a restarted session did not recover within 10s: %v\n%s",
				err, proxy.stderr.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// A downstream that gains a tool mid-run announces tools/list_changed, and the
// proxy must re-list and re-publish it. SSE downstreams push the notification
// on their event stream; a modern streamable-http downstream delivers it on
// the subscriptions/listen stream the proxy opted in to.
func TestDownstreamListChangedRefreshesCatalog(t *testing.T) {
	skipShort(t)
	t.Parallel()

	for _, transportType := range []string{"sse", "streamable-http"} {
		t.Run(transportType, func(t *testing.T) {
			t.Parallel()

			mcpServer := newEchoMCPServer()
			var downstream *httptest.Server
			var downstreamURL string
			if transportType == "sse" {
				downstream = httptest.NewServer(server.NewSSEServer(mcpServer))
				downstreamURL = downstream.URL + "/sse"
			} else {
				downstream = httptest.NewServer(server.NewStreamableHTTPServer(mcpServer))
				downstreamURL = downstream.URL + "/mcp"
			}
			t.Cleanup(func() {
				downstream.CloseClientConnections()
				downstream.Close()
			})

			configPath, addr := remoteConfig(t, transportType, downstreamURL)
			proxy := startProxy(t, configPath, addr)
			mcpClient := proxy.connect(t, "streamable-http", "remote")

			toolNames := func() []string {
				listed, err := mcpClient.ListTools(testContext(t), mcp.ListToolsRequest{})
				if err != nil {
					t.Fatalf("list tools through the proxy: %v", err)
				}
				names := make([]string, 0, len(listed.Tools))
				for _, tool := range listed.Tools {
					names = append(names, tool.Name)
				}
				slices.Sort(names)
				return names
			}
			if got := toolNames(); !slices.Equal(got, []string{"echo"}) {
				t.Fatalf("tools before the change = %v, want [echo]", got)
			}

			mcpServer.AddTool(
				mcp.NewTool("added"),
				func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText("new"), nil
				},
			)

			deadline := time.Now().Add(10 * time.Second)
			for {
				if got := toolNames(); slices.Equal(got, []string{"added", "echo"}) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the added tool did not reach the proxy catalog within 10s\n%s",
						proxy.stderr.String())
				}
				time.Sleep(200 * time.Millisecond)
			}
		})
	}
}
