package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Use a real handshake for successful cases. A GET on a streamable route
// can return 405 even when the request made it past authentication.
func assertRouteStatus(t *testing.T, p *proxy, transport, name, host, auth string, want int) {
	t.Helper()
	endpoint := p.baseURL + mcpPath(transport, name)
	method, body := http.MethodGet, ""
	if transport == "streamable-http" {
		method = http.MethodPost
		body = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}`
	}
	req, err := http.NewRequestWithContext(t.Context(), method, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := probeClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		t.Errorf("%s %s, Host %q: status %d, want %d", method, name, req.Host, resp.StatusCode, want)
	}
}

func TestRemoteConfigAndRouteAuth(t *testing.T) {
	skipShort(t)
	t.Parallel()
	downstream, recorder, _ := startDownstreamMCP(t, "streamable-http")
	addr := freeAddr(t)
	const publicHost = "gateway.example.org"
	config := fmt.Sprintf(`{
		"mcpProxy":{"addr":%q,"baseURL":"https://%s","name":"remote","version":"1",
			"options":{"authTokens":["${MCP_PROXY_TEST_TOKEN}"]}},
		"mcpServers":{
			"inherited":{"url":%[3]q},
			"public":{"url":%[3]q,"options":{"authTokens":[]}},
			"private":{"url":%[3]q,"options":{"authTokens":["custom","rotated"]}}
		}
	}`, addr, publicHost, downstream)
	var hits atomic.Int32
	dst := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Referer() != "" || r.Header.Get("X-Config-Key") != "" || r.Header.Get("Authorization") != "" {
			t.Error("credentials reached the redirect destination")
		}
		_, _ = w.Write([]byte(config))
	}))
	t.Cleanup(dst.Close)
	src := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Config-Key") != "key:one" || r.Header.Get("Authorization") != "Bearer test-config" {
			t.Error("config request headers missing")
		}
		http.Redirect(w, r, dst.URL+"/config.json", http.StatusFound)
	}))
	t.Cleanup(src.Close)
	source := src.URL + "/current?token=private-source"
	const headers = "X-Config-Key:key:one;Authorization:Bearer test-config"
	args := []string{"-config", source, "-http-headers", headers, "-check-config"}
	for _, tc := range []struct {
		flags []string
		want  string
	}{
		{nil, "certificate"},
		{[]string{"-insecure"}, "outside the allowed origins"},
		{[]string{"-insecure", "-config-origin", dst.URL}, "outside the allowed origins"},
	} {
		_, log, err := runCLI(t, append(args, tc.flags...)...)
		checkExit(t, err, 1, log)
		if !strings.Contains(log, tc.want) || strings.Contains(log, "private-source") {
			t.Fatalf("expected redacted %q failure, got %s", tc.want, log)
		}
	}
	if hits.Load() != 0 {
		t.Fatal("disallowed destination was contacted")
	}
	flags := []string{"-insecure", "-config-origin", src.URL, "-config-origin", dst.URL, "-http-headers", headers}
	out, log, err := runCLI(t, append(flags, "-config", source, "-check-config")...)
	checkExit(t, err, 0, log)
	if hits.Load() != 1 || !strings.Contains(out, "3 MCP server(s)") || len(recorder.values("Authorization")) != 0 {
		t.Fatalf("check-config must fetch only the config, got %s", out)
	}

	p := launchProxy(t, source, addr, flags...)
	p.waitForReady(t)
	assertRouteStatus(t, p, "streamable-http", "inherited", "", testAuthToken, http.StatusOK)
	assertRouteStatus(t, p, "streamable-http", "inherited", "", "", http.StatusUnauthorized)
	assertRouteStatus(t, p, "streamable-http", "private", "", testAuthToken, http.StatusUnauthorized)
	assertRouteStatus(t, p, "streamable-http", "private", publicHost+":443", "Bearer rotated", http.StatusOK)
	assertRouteStatus(t, p, "streamable-http", "public", "", "", http.StatusOK)
	assertRouteStatus(t, p, "streamable-http", "public", "unrelated.invalid", "", http.StatusForbidden)
	c := p.connect(t, "streamable-http", "inherited")
	if got := callToolText(t, c, "echo", map[string]any{"message": "live"}); got != "downstream:live" {
		t.Fatal(got)
	}
	for _, header := range recorder.values("Authorization") {
		if header != "" {
			t.Fatal("config or caller credential reached the downstream")
		}
	}
	p.stop(t)

	p = launchProxy(t, source, addr, append(flags, "-expand-env=false")...)
	p.waitForReady(t)
	assertRouteStatus(t, p, "streamable-http", "inherited", "", testAuthToken, http.StatusUnauthorized)
	assertRouteStatus(t, p, "streamable-http", "inherited", "", "${MCP_PROXY_TEST_TOKEN}", http.StatusOK)
}

func TestConfigTimeoutCancelsFetch(t *testing.T) {
	skipShort(t)
	t.Parallel()
	cancelled := make(chan struct{})
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
		close(cancelled)
	}))
	t.Cleanup(func() { src.CloseClientConnections(); src.Close() })
	_, log, err := runCLI(t, "-config", src.URL+"/config?api_key=private-source", "-http-timeout", "1", "-check-config")
	checkExit(t, err, 1, log)
	if strings.Contains(log, "private-source") || !strings.Contains(log, "deadline exceeded") {
		t.Fatalf("unexpected timeout diagnostic: %s", log)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("config fetch continued after the CLI timeout")
	}
}
