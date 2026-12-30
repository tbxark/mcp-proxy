package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// autoReconnectConfig points the proxy at a downstream URL with the given
// per-server options, so a test can toggle autoReconnect without a template.
func autoReconnectConfig(t *testing.T, transport, downstreamURL, extraOptions string) (string, string) {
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
      "transportType": "%[4]s",
      "url": "%[2]s",
      "options": %[3]s
    }
  }
}`, addr, downstreamURL, extraOptions, transport))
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
	configPath, addr := autoReconnectConfig(t, "streamable-http", downstreamURL,
		`{"autoReconnect": true, "reconnectInterval": "100ms"}`)

	proxy := launchProxy(t, configPath, addr)

	// Nothing has connected, so the proxy reports that it has no routes and the
	// endpoint 404s - the state the retry exists to escape.
	proxy.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"unavailable"`)
	if got := proxy.get(t, "/remote/mcp"); got != http.StatusNotFound {
		t.Errorf("route before the backend exists = %d, want 404", got)
	}

	// Bring the backend up on the address the proxy is already retrying.
	handler, _ := newDownstreamHandler("streamable-http", newEchoMCPServer())
	serveOnAddr(t, downstreamAddr, handler)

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

	for _, transport := range []string{"sse", "streamable-http"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			downstreamAddr := freeAddr(t)
			handler, suffix := newDownstreamHandler(transport, newEchoMCPServer())
			downstream := serveOnAddr(t, downstreamAddr, handler)
			configPath, addr := autoReconnectConfig(t, transport, downstream.URL+suffix,
				`{"autoReconnect": true, "reconnectInterval": "100ms"}`)

			proxy := startProxy(t, configPath, addr)

			mcpClient := proxy.connect(t, "streamable-http", "remote")
			if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "before"}); got != "downstream:before" {
				t.Fatalf("echo before the drop = %q, want %q", got, "downstream:before")
			}

			// Observe the outage before restarting. A stateless endpoint accepting
			// new requests on the same port is not proof that discovery ran again.
			downstream.CloseClientConnections()
			downstream.Close()
			proxy.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"degraded"`)
			replacement := server.NewMCPServer("replacement", "2", server.WithToolCapabilities(false))
			replacement.AddTool(mcp.NewTool("generation"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultText("second"), nil
			})
			next, _ := newDownstreamHandler(transport, replacement)
			serveOnAddr(t, downstreamAddr, next)
			proxy.waitForReady(t)
			listed, err := mcpClient.ListTools(testContext(t), mcp.ListToolsRequest{})
			if err != nil || len(listed.Tools) != 1 || listed.Tools[0].Name != "generation" {
				t.Fatalf("replacement catalog not published: %+v, %v", listed, err)
			}
			if got := callToolText(t, mcpClient, "generation", nil); got != "second" {
				t.Fatalf("replacement returned %q", got)
			}
		})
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

	proxy.waitForLog(t, "Retrying connection", 2)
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
	proxy.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"unavailable"`)
	logs := proxy.stderr.String()
	if strings.Count(logs, "Failed to start client") != 1 {
		t.Errorf("a terminal startup failure was not logged as an error\n%s", logs)
	}
	if strings.Contains(logs, "Retrying connection") {
		t.Errorf("autoReconnect is off, so nothing should be retried\n%s", logs)
	}
}

// A downstream that requires interactive OAuth can never connect on its own, so
// autoReconnect must stop retrying it and say so once, rather than hammering the
// provider every interval forever. Start with an empty token store.
func TestAutoReconnectStopsOnPermanentAuthError(t *testing.T) {
	skipShort(t)
	t.Parallel()
	base := startOAuthServer(t)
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
}`, addr, base))

	proxy := launchProxy(t, configPath, addr)
	proxy.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"unavailable"`)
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
	configPath, addr := autoReconnectConfig(t, "streamable-http", "http://"+downstreamAddr+"/mcp",
		`{"autoReconnect":true,"pingInterval":"1h"}`)

	// The default SDK server accepts unknown session IDs and the modern
	// protocol has no sessions. Use a validating legacy server for this test.
	var executions atomic.Int32
	stateful := func(recorder *downstreamRecorder) *httptest.Server {
		s := server.NewMCPServer("stateful", "1", server.WithToolCapabilities(false))
		s.AddTool(mcp.NewTool("increment"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(fmt.Sprint(executions.Add(1))), nil
		})
		handler := server.NewStreamableHTTPServer(s, server.WithStateful(true),
			server.WithStreamableHTTPProtocolVersions(mcp.LegacyProtocolVersions()...))
		return serveOnAddr(t, downstreamAddr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && r.Header.Get(server.HeaderKeySessionID) != "" {
				recorder.record(r.Header)
			}
			handler.ServeHTTP(w, r)
		}))
	}
	var before, after downstreamRecorder
	downstream := stateful(&before)
	proxy := startProxy(t, configPath, addr)
	c := proxy.connect(t, "streamable-http", "remote")
	if got := callToolText(t, c, "increment", nil); got != "1" {
		t.Fatalf("initial call returned %q", got)
	}
	ids := before.values(server.HeaderKeySessionID)
	if len(ids) == 0 {
		t.Fatal("downstream never received a session ID")
	}
	firstID := ids[len(ids)-1]

	downstream.CloseClientConnections()
	downstream.Close()
	stateful(&after)
	// A single business call must recover and reach the new handler once.
	if got := callToolText(t, c, "increment", nil); got != "2" || executions.Load() != 2 {
		t.Fatalf("call after restart returned %q, total executions %d", got, executions.Load())
	}
	ids = after.values(server.HeaderKeySessionID)
	if len(ids) < 2 || ids[0] != firstID || ids[len(ids)-1] == firstID {
		t.Fatalf("expected a rejected old session then a fresh session, got %v", ids)
	}
}
