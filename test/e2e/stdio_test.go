package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
)

// The stdio tests run the real binary against a real MCP server subprocess and
// speak MCP to it over HTTP, so they cover what unit tests cannot: tool
// filtering, pagination, auth, env reaching the subprocess, readiness, and
// graceful shutdown.

func TestStdioServerOverHTTP(t *testing.T) {
	skipShort(t)
	t.Parallel()

	for _, serverType := range []string{"streamable-http", "sse"} {
		t.Run(serverType, func(t *testing.T) {
			t.Parallel()

			configPath, addr := stdioConfig(t, serverType)
			proxy := startProxy(t, configPath, addr)

			checkHealthEndpoints(t, proxy)
			checkAuth(t, proxy, serverType)
			if got := proxy.get(t, mcpPath(serverType, "off")); got != http.StatusNotFound {
				t.Errorf("disabled server route = %d, want 404 (it must not be mounted)", got)
			}

			mcpClient := proxy.connect(t, serverType, "fixture")
			checkTools(t, mcpClient)
			checkPrompts(t, mcpClient)
			checkResources(t, mcpClient)

			proxy.stop(t)
			assertPortReleased(t, addr)
		})
	}
}

func TestStdioListChanged(t *testing.T) {
	skipShort(t)
	t.Parallel()

	addr := freeAddr(t)
	config := fmt.Sprintf(`{
		"mcpProxy": {"addr":"%[1]s","baseURL":"http://%[1]s","type":"streamable-http","name":"test","version":"1"},
		"mcpServers": {
			"modern": {"command":"%[2]s"},
			"legacy": {"command":"%[2]s","args":["--legacy"]}
		}
	}`, addr, filepath.ToSlash(buildFixture(t)))
	p := startProxy(t, writeConfig(t, config), addr)
	for _, name := range []string{"modern", "legacy"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := p.connect(t, "streamable-http", name)
			callToolText(t, c, "once", nil)
			for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
				list, err := c.ListTools(testContext(t), mcp.ListToolsRequest{})
				if err != nil {
					t.Fatal(err)
				}
				if !slices.ContainsFunc(list.Tools, func(tool mcp.Tool) bool { return tool.Name == "once" }) {
					return
				}
			}
			t.Fatal("removed tool still listed after tools/list_changed")
		})
	}
}

func checkHealthEndpoints(t *testing.T, proxy *proxy) {
	t.Helper()

	var health struct {
		Name        string `json:"name"`
		ServerCount int    `json:"serverCount"`
		Status      string `json:"status"`
		Version     string `json:"version"`
	}
	resp, err := probeClient.Get(proxy.baseURL + "/_healthz")
	if err != nil {
		t.Fatalf("GET /_healthz: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/_healthz status = %d, want 200", resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil {
		t.Fatalf("decode /_healthz body: %v", err)
	}
	if health.Name != "integration-proxy" || health.Version != "9.9.9" || health.Status != "ok" {
		t.Errorf("health document = %+v, want the configured name/version and status ok", health)
	}
	// "off" is disabled, so only "fixture" counts.
	if health.ServerCount != 1 {
		t.Errorf("health serverCount = %d, want 1 (disabled servers excluded)", health.ServerCount)
	}
	for _, path := range []string{"/_healthz", "/_readyz"} {
		head, err := probeClient.Head(proxy.baseURL + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = head.Body.Close()
		if head.StatusCode != http.StatusOK {
			t.Errorf("HEAD %s = %d, want 200", path, head.StatusCode)
		}
		post, err := probeClient.Post(proxy.baseURL+path, "text/plain", nil)
		if err != nil {
			t.Fatal(err)
		}
		_ = post.Body.Close()
		if post.StatusCode != http.StatusMethodNotAllowed || !strings.Contains(post.Header.Get("Allow"), "GET") {
			t.Errorf("POST %s = %d, Allow %q", path, post.StatusCode, post.Header.Get("Allow"))
		}
	}
}

func checkAuth(t *testing.T, proxy *proxy, serverType string) {
	t.Helper()

	tests := []struct {
		header string
		want   int
	}{
		{"", http.StatusUnauthorized},
		{"Bearer wrong-token", http.StatusUnauthorized},
		{"Bearer ", http.StatusUnauthorized},
		{"bearer " + testAuthToken, http.StatusOK},
		{testAuthToken, http.StatusOK},
	}
	for _, tt := range tests {
		assertRouteStatus(t, proxy, serverType, "fixture", "", tt.header, tt.want)
	}
}

func checkTools(t *testing.T, mcpClient *client.Client) {
	t.Helper()

	tools, err := mcpClient.ListTools(testContext(t), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	names := make([]string, 0, len(tools.Tools))
	for _, tool := range tools.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	// The fixture serves tools two per page. Check both pagination and the
	// exclusion of "blocked" by the tool filter.
	want := []string{"add", "echo", "fail", "getenv", "hang", "noisy_stderr", "once", "pid"}
	if !slices.Equal(names, want) {
		t.Fatalf("tools = %v, want %v (blocked tool filtered, all pages fetched)", names, want)
	}

	t.Run("echo", func(t *testing.T) {
		if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "hello proxy"}); got != "hello proxy" {
			t.Errorf("echo = %q, want %q", got, "hello proxy")
		}
	})

	t.Run("add", func(t *testing.T) {
		if got := callToolText(t, mcpClient, "add", map[string]any{"a": 2, "b": 40}); got != "42" {
			t.Errorf("add = %q, want %q", got, "42")
		}
	})

	// mcpServers.fixture.env has to reach the stdio subprocess.
	t.Run("env passed to subprocess", func(t *testing.T) {
		if got := callToolText(t, mcpClient, "getenv", map[string]any{"name": "MCP_PROXY_TEST_ENV"}); got != testEnvValue {
			t.Errorf("getenv = %q, want %q", got, testEnvValue)
		}
	})

	// A tool that fails in-band must arrive as an error result, not as a
	// transport failure.
	t.Run("tool error", func(t *testing.T) {
		result, err := callTool(t, mcpClient, "fail", nil)
		if err != nil {
			t.Fatalf("call fail: %v", err)
		}
		if !result.IsError {
			t.Errorf("fail result IsError = false, want true")
		}
		if text := resultText(t, result); !strings.Contains(text, "intentional tool failure") {
			t.Errorf("fail result = %q, want the downstream error message", text)
		}
	})

	t.Run("blocked tool unreachable", func(t *testing.T) {
		result, err := callTool(t, mcpClient, "blocked", nil)
		if err == nil && !result.IsError {
			t.Errorf("blocked tool was callable through the proxy: %+v", result)
		}
	})
}

func checkPrompts(t *testing.T, mcpClient *client.Client) {
	t.Helper()

	ctx := testContext(t)
	prompts, err := mcpClient.ListPrompts(ctx, mcp.ListPromptsRequest{})
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	names := make([]string, 0, len(prompts.Prompts))
	for _, prompt := range prompts.Prompts {
		names = append(names, prompt.Name)
	}
	slices.Sort(names)
	// Three prompts at two per page: another multi-page listing.
	if want := []string{"greeting", "summarize", "translate"}; !slices.Equal(names, want) {
		t.Fatalf("prompts = %v, want %v (all pages fetched)", names, want)
	}

	request := mcp.GetPromptRequest{}
	request.Params.Name = "greeting"
	request.Params.Arguments = map[string]string{"name": "mcp-proxy"}
	result, err := mcpClient.GetPrompt(ctx, request)
	if err != nil {
		t.Fatalf("get prompt: %v", err)
	}
	if len(result.Messages) != 1 {
		t.Fatalf("prompt messages = %d, want 1", len(result.Messages))
	}
	text, ok := mcp.AsTextContent(result.Messages[0].Content)
	if !ok {
		t.Fatalf("prompt content type = %T, want text", result.Messages[0].Content)
	}
	if text.Text != "Hello, mcp-proxy!" {
		t.Errorf("prompt text = %q, want %q", text.Text, "Hello, mcp-proxy!")
	}
}

func checkResources(t *testing.T, mcpClient *client.Client) {
	t.Helper()

	ctx := testContext(t)
	resources, err := mcpClient.ListResources(ctx, mcp.ListResourcesRequest{})
	if err != nil {
		t.Fatalf("list resources: %v", err)
	}
	uris := make([]string, 0, len(resources.Resources))
	for _, resource := range resources.Resources {
		uris = append(uris, resource.URI)
	}
	slices.Sort(uris)
	want := []string{"test://static/config", "test://static/notes", "test://static/readme"}
	if !slices.Equal(uris, want) {
		t.Fatalf("resources = %v, want %v (all pages fetched)", uris, want)
	}

	if got := readResourceText(t, mcpClient, "test://static/readme"); got != "static readme contents" {
		t.Errorf("readme contents = %q, want %q", got, "static readme contents")
	}

	templates, err := mcpClient.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
	if err != nil {
		t.Fatalf("list resource templates: %v", err)
	}
	if len(templates.ResourceTemplates) != 1 {
		t.Fatalf("resource templates = %d, want 1", len(templates.ResourceTemplates))
	}
	if uri := templates.ResourceTemplates[0].URITemplate.Raw(); uri != "test://echo/{word}" {
		t.Errorf("template URI = %q, want %q", uri, "test://echo/{word}")
	}
	if got := readResourceText(t, mcpClient, "test://echo/hi"); got != "echo:hi" {
		t.Errorf("templated resource = %q, want %q", got, "echo:hi")
	}
}

func fixturePID(t *testing.T, c *client.Client) int {
	t.Helper()
	pid, err := strconv.Atoi(callToolText(t, c, "pid", nil))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid fixture pid %d: %v", pid, err)
	}
	return pid
}

func TestStdioAutoReconnectReplacesChild(t *testing.T) {
	skipShort(t)
	t.Parallel()

	addr := freeAddr(t)
	cfg := fmt.Sprintf(configTemplate, addr, "streamable-http", filepath.ToSlash(buildFixture(t)), testEnvValue)
	cfg = strings.Replace(cfg, `"logEnabled": true`, `"logEnabled": true, "autoReconnect": true`, 1)
	p := startProxy(t, writeConfig(t, cfg), addr)
	c := p.connect(t, "streamable-http", "fixture")
	child := fixturePID(t, c)
	if err := syscall.Kill(child, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	p.waitForLog(t, "Reconnected downstream", 1)
	p.waitForReady(t)
	if next := fixturePID(t, c); child == next {
		t.Fatalf("still talking to the old process %d", child)
	}
	if got := callToolText(t, c, "getenv", map[string]any{"name": "MCP_PROXY_TEST_ENV"}); got != testEnvValue {
		t.Fatalf("replacement child lost its configured environment: %q", got)
	}
}

// Readiness has to track the downstream connection, not just startup: once the
// stdio subprocess dies every call through that route fails, and a load
// balancer should stop sending traffic here.
func TestReadinessReflectsDownstreamHealth(t *testing.T) {
	skipShort(t)
	t.Parallel()

	addr := freeAddr(t)
	const route = "fixture/private-path-token"
	cfg := fmt.Sprintf(configTemplate, addr, "streamable-http", filepath.ToSlash(buildFixture(t)), testEnvValue)
	configPath := writeConfig(t, strings.Replace(cfg, `"fixture":`, `"`+route+`":`, 1))
	proxy := startProxy(t, configPath, addr)

	mcpClient := proxy.connect(t, "streamable-http", route)
	pid := fixturePID(t, mcpClient)

	// A healthy server must survive several ping cycles: if pinging were broken
	// or unsupported, readiness would flap to 503 on its own.
	for range 5 {
		time.Sleep(250 * time.Millisecond)
		if code, body := proxy.ready(t); code != http.StatusOK {
			t.Fatalf("/_readyz = %d %s while the downstream is healthy", code, body)
		}
	}

	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill downstream pid %d: %v", pid, err)
	}

	body := proxy.waitForReadyState(t, http.StatusServiceUnavailable)
	if !strings.Contains(body, `"status":"degraded"`) || !strings.Contains(body, `"unhealthy":["fixture/[redacted]"]`) {
		t.Errorf("/_readyz body = %s, want degraded with the fixture named", body)
	}

	if strings.Contains(body, "private-path-token") || strings.Contains(proxy.stderr.String(), "private-path-token") {
		t.Fatal("route credential appeared in readiness or proxy logs")
	}

	// Liveness is about the proxy process, so it stays OK.
	if got := proxy.get(t, "/_healthz"); got != http.StatusOK {
		t.Errorf("/_healthz = %d after the downstream died, want 200", got)
	}

	// A downstream that died must not make the proxy's own exit status non-zero.
	proxy.stop(t)
}

// promptFilter and resourceFilter take effect through the real config path:
// the hidden prompt cannot be fetched, and a URI the block list names stays
// unreadable even though the template serving it is still exposed.
func TestFiltersBlockPromptsAndResourceReads(t *testing.T) {
	skipShort(t)
	t.Parallel()

	addr := freeAddr(t)
	fixture := buildFixture(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "`+testGracePeriod+`",
    "options": {"authTokens": ["`+testAuthToken+`"]}
  },
  "mcpServers": {
    "fixture": {
      "command": "%[2]s",
      "options": {
        "promptFilter": {"mode": "block", "list": ["summarize"]},
        "resourceFilter": {"mode": "block", "list": ["test://echo/secret"]}
      }
    }
  }
}`, addr, filepath.ToSlash(fixture)))

	proxy := startProxy(t, configPath, addr)
	mcpClient := proxy.connect(t, "streamable-http", "fixture")

	ctx := testContext(t)
	prompts, err := mcpClient.ListPrompts(ctx, mcp.ListPromptsRequest{})
	if err != nil {
		t.Fatalf("list prompts: %v", err)
	}
	promptNames := make([]string, 0, len(prompts.Prompts))
	for _, prompt := range prompts.Prompts {
		promptNames = append(promptNames, prompt.Name)
	}
	slices.Sort(promptNames)
	if want := []string{"greeting", "translate"}; !slices.Equal(promptNames, want) {
		t.Fatalf("prompts = %v, want %v (summarize filtered)", promptNames, want)
	}

	getPrompt := mcp.GetPromptRequest{}
	getPrompt.Params.Name = "summarize"
	if _, err := mcpClient.GetPrompt(ctx, getPrompt); err == nil {
		t.Error("the filtered prompt was still fetchable")
	}

	// The echo template is exposed, but the blocked URI must still refuse: the
	// filter is enforced at read time, not only at listing.
	if got := readResourceText(t, mcpClient, "test://echo/hi"); got != "echo:hi" {
		t.Errorf("templated resource = %q, want %q", got, "echo:hi")
	}
	for _, uri := range []string{"test://echo/secret", "test://echo/%73ecret", "test://echo/s%65cret", "test://echo/secret#fragment"} {
		read := mcp.ReadResourceRequest{}
		read.Params.URI = uri
		if _, err := mcpClient.ReadResource(ctx, read); err == nil {
			t.Errorf("the block-listed URI %q was readable through the exposed template", uri)
		}
	}
	if got := readResourceText(t, mcpClient, "test://echo/Secret"); got != "echo:Secret" {
		t.Errorf("case-sensitive resource path: %q", got)
	}
}

func TestEscapedBasePath(t *testing.T) {
	skipShort(t)
	t.Parallel()
	const prefix = "/my%20proxy/%7Bname%7D"
	for _, transport := range []string{"sse", "streamable-http"} {
		t.Run(transport, func(t *testing.T) {
			t.Parallel()
			addr := freeAddr(t)
			config := fmt.Sprintf(`{
				"mcpProxy":{"baseURL":"http://%[1]s%[2]s","addr":"%[1]s","name":"test","version":"1","type":"%[3]s"},
				"mcpServers":{"team/notes":{"command":%[4]q}}
			}`, addr, prefix, transport, filepath.ToSlash(buildFixture(t)))
			p := startProxy(t, writeConfig(t, config), addr)
			p.baseURL += prefix
			c := p.connect(t, transport, "team/notes")
			if got := callToolText(t, c, "echo", map[string]any{"message": "ok"}); got != "ok" {
				t.Fatalf("echo = %q, want ok", got)
			}
		})
	}
}
