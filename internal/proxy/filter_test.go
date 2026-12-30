package proxy

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
)

func TestToolFilterFunc(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		options *config.Options
		tool    string
		want    bool
	}{
		{name: "nil options allows", options: nil, tool: "any", want: true},
		{name: "nil filter allows", options: &config.Options{}, tool: "any", want: true},
		{name: "allow list membership", options: &config.Options{ToolFilter: &config.Filter{Mode: config.FilterAllow, List: []string{"a"}}}, tool: "a", want: true},
		{name: "allow list exclusion", options: &config.Options{ToolFilter: &config.Filter{Mode: config.FilterAllow, List: []string{"a"}}}, tool: "b", want: false},
		{name: "empty block list allows", options: &config.Options{ToolFilter: &config.Filter{Mode: config.FilterBlock}}, tool: "any", want: true},
		{name: "block list excludes", options: &config.Options{ToolFilter: &config.Filter{Mode: config.FilterBlock, List: []string{"b"}}}, tool: "b", want: false},
		// Validation rejects unknown modes, so this is only reachable with a
		// programmatically built config; it fails closed.
		{name: "unknown mode hides all", options: &config.Options{ToolFilter: &config.Filter{Mode: config.FilterMode("nonsense")}}, tool: "any", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := toolFilterFunc("test", tt.options)(tt.tool); got != tt.want {
				t.Errorf("toolFilterFunc(%s)(%s) = %v, want %v", tt.name, tt.tool, got, tt.want)
			}
		})
	}
}

func TestCatalogFilterFuncSemantics(t *testing.T) {
	t.Parallel()

	allow := func(list ...string) *config.Filter {
		return &config.Filter{Mode: config.FilterAllow, List: list}
	}
	block := func(list ...string) *config.Filter {
		return &config.Filter{Mode: config.FilterBlock, List: list}
	}
	tests := []struct {
		name   string
		filter *config.Filter
		keys   []string
		want   bool
	}{
		{name: "nil filter allows", filter: nil, keys: []string{"a"}, want: true},
		// An empty allow list cannot come from a validated config; a
		// programmatic one matches nothing and exposes nothing.
		{name: "empty allow list exposes nothing", filter: allow(), keys: []string{"a"}, want: false},
		{name: "allow matches first key", filter: allow("uri://a"), keys: []string{"uri://a", "a"}, want: true},
		{name: "allow matches second key", filter: allow("a"), keys: []string{"uri://a", "a"}, want: true},
		{name: "allow excludes unlisted", filter: allow("b"), keys: []string{"uri://a", "a"}, want: false},
		{name: "empty block list allows", filter: block(), keys: []string{"a"}, want: true},
		{name: "block hides by any key", filter: block("a"), keys: []string{"uri://a", "a"}, want: false},
		{name: "block keeps unlisted", filter: block("b"), keys: []string{"uri://a", "a"}, want: true},
		{name: "mode is case-insensitive", filter: &config.Filter{Mode: "BLOCK", List: []string{"a"}}, keys: []string{"a"}, want: false},
		{name: "unknown mode fails closed", filter: &config.Filter{Mode: "nonsense", List: []string{"a"}}, keys: []string{"b"}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resourceFilterFunc("test", &config.Options{ResourceFilter: tt.filter})(tt.keys...)
			if got != tt.want {
				t.Errorf("resourceFilter = %v, want %v", got, tt.want)
			}
			got = promptFilterFunc("test", &config.Options{PromptFilter: tt.filter})(tt.keys...)
			if got != tt.want {
				t.Errorf("promptFilter = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestToolFilterIgnoresResourceAndPromptFilters(t *testing.T) {
	t.Parallel()

	options := &config.Options{
		ResourceFilter: &config.Filter{Mode: config.FilterAllow},
		PromptFilter:   &config.Filter{Mode: config.FilterAllow},
	}
	if !toolFilterFunc("test", options)("any") {
		t.Fatal("resourceFilter/promptFilter must not affect tools")
	}
	if !resourceFilterFunc("test", &config.Options{ToolFilter: &config.Filter{Mode: config.FilterAllow, List: []string{"x"}}})("any") {
		t.Fatal("toolFilter must not affect resources")
	}
}

func TestResourceAndPromptFiltersApplyToCatalog(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	downstream.setPrompts("greet", "internal")
	downstream.setResources("test://public", "test://secret")
	downstream.setResourceTemplates(
		map[string]any{"name": "echo", "uriTemplate": "test://echo/{word}"},
		map[string]any{"name": "dump", "uriTemplate": "test://dump/{id}"},
	)

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
		Options: &config.Options{
			ResourceFilter: &config.Filter{Mode: config.FilterBlock, List: []string{"test://secret", "dump"}},
			PromptFilter:   &config.Filter{Mode: config.FilterAllow, List: []string{"greet"}},
		},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	if err := mcpClient.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}

	if got := serverListNames(t, proxyServer, "resources/list", "resources", "uri"); !slices.Equal(got, []string{"test://public"}) {
		t.Errorf("resources = %v, want [test://public]", got)
	}
	if got := serverResourceTemplateNames(t, proxyServer); !slices.Equal(got, []string{"echo"}) {
		t.Errorf("resource templates = %v, want [echo]", got)
	}
	if got := serverListNames(t, proxyServer, "prompts/list", "prompts", "name"); !slices.Equal(got, []string{"greet"}) {
		t.Errorf("prompts = %v, want [greet]", got)
	}
}

// A URI hidden by a block list must not be readable through an exposed
// template that happens to match it, whatever way it is spelled.
func TestBlockedResourceIsNotReadableThroughTemplate(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	downstream.setResources("test://echo/secret", "test://echo/hidden")
	downstream.setResourceName("test://echo/hidden", "hidden-doc")
	downstream.setResourceTemplates(
		map[string]any{"name": "echo", "uriTemplate": "test://echo/{word}"},
		map[string]any{"name": "dump", "uriTemplate": "test://dump/{id}"},
	)

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
		Options: &config.Options{
			ResourceFilter: &config.Filter{Mode: config.FilterBlock, List: []string{"test://echo/secret", "hidden-doc", "test://dump/{id}"}},
		},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	if err := mcpClient.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	if got := serverResourceTemplateNames(t, proxyServer); !slices.Equal(got, []string{"echo"}) {
		t.Fatalf("templates = %v, want [echo] (dump blocked by uriTemplate)", got)
	}

	// Each spelling must fail. Some are refused by the proxy's check, others
	// never match the template in mcp-go; either way none may be served.
	for _, uri := range []string{
		"test://echo/secret",
		"test://echo/%73ecret",
		"test://echo/secret#frag",
		"TEST://ECHO/secret",
		"test://echo/hidden", // hidden by name, not by URI
	} {
		if msg := readResourceError(t, proxyServer, uri); msg == "" {
			t.Errorf("read %q was served", uri)
		}
	}
	for _, uri := range []string{"test://echo/secret", "test://echo/%73ecret", "test://echo/hidden"} {
		if msg := readResourceError(t, proxyServer, uri); !strings.Contains(msg, "not available") {
			t.Errorf("read %q: error = %q, want the proxy's refusal", uri, msg)
		}
	}
	if msg := readResourceError(t, proxyServer, "test://echo/other"); msg != "" {
		t.Errorf("read of an unblocked URI failed: %q", msg)
	}
}

func TestNormalizeResourceURI(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"test://echo/secret":      "test://echo/secret",
		"TEST://Echo/Secret":      "test://echo/Secret",
		"test://echo/%73ecret":    "test://echo/secret",
		"test://echo/a%2fb":       "test://echo/a%2Fb",
		"test://echo/x#fragment":  "test://echo/x",
		"file:///etc/%70asswd":    "file:///etc/passwd",
		"urn:Example:%7Eitem":     "urn:Example:~item",
		"no-scheme/path%41":       "no-scheme/pathA",
		"test://h?q=%41#f":        "test://h?q=A",
		"test://echo/bad%zzvalue": "test://echo/bad%zzvalue",
		"test://echo/%7%30ass":    "test://echo/pass",
	}
	for in, want := range tests {
		if got := normalizeResourceURI(in); got != want {
			t.Errorf("normalizeResourceURI(%q) = %q, want %q", in, got, want)
		}
	}
}

// Allow mode exposes a template by name, and with it every URI it matches.
func TestAllowedTemplateByName(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	downstream.setResourceTemplates(
		map[string]any{"name": "echo", "uriTemplate": "test://echo/{word}"},
		map[string]any{"name": "dump", "uriTemplate": "test://dump/{id}"},
	)
	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
		Options:       &config.Options{ResourceFilter: &config.Filter{Mode: config.FilterAllow, List: []string{"echo"}}},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()
	proxyServer := newProxyServerForTest(t)
	if err := mcpClient.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	if got := serverResourceTemplateNames(t, proxyServer); !slices.Equal(got, []string{"echo"}) {
		t.Fatalf("templates = %v, want [echo]", got)
	}
	if msg := readResourceError(t, proxyServer, "test://echo/anything"); msg != "" {
		t.Errorf("read through the allowed template failed: %q", msg)
	}
	if msg := readResourceError(t, proxyServer, "test://dump/1"); msg == "" {
		t.Error("read through a template that is not allowed succeeded")
	}
}

// serverListNames reads back one field of every entry a list method returns.
func serverListNames(t *testing.T, mcpServer *server.MCPServer, method, resultKey, field string) []string {
	t.Helper()

	resp := mcpServer.HandleMessage(context.Background(), []byte(`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{}}`))
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal %s response: %v", method, err)
	}
	var decoded struct {
		Result map[string][]map[string]any `json:"result"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal %s response: %v (%s)", method, err, raw)
	}
	names := make([]string, 0)
	for _, entry := range decoded.Result[resultKey] {
		if value, ok := entry[field].(string); ok {
			names = append(names, value)
		}
	}
	slices.Sort(names)
	return names
}

// readResourceError performs resources/read on the proxy-side server and
// returns the JSON-RPC error message, or "" on success.
func readResourceError(t *testing.T, mcpServer *server.MCPServer, uri string) string {
	t.Helper()

	request, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "resources/read",
		"params": map[string]any{"uri": uri},
	})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	raw, err := json.Marshal(mcpServer.HandleMessage(context.Background(), request))
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	var decoded struct {
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	if decoded.Error == nil {
		return ""
	}
	return decoded.Error.Message
}

// An empty allow list cannot come from a validated config; a programmatic one
// matches nothing, so resources, templates and prompts are all hidden while
// tools (which have no filter here) still show.
func TestEmptyAllowListHidesAllResourcesAndPrompts(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	downstream.setPrompts("greet")
	downstream.setResources("test://public")
	downstream.setResourceTemplates(map[string]any{"name": "echo", "uriTemplate": "test://echo/{word}"})

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
		Options: &config.Options{
			ResourceFilter: &config.Filter{Mode: config.FilterAllow},
			PromptFilter:   &config.Filter{Mode: config.FilterAllow},
		},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	if err := mcpClient.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	if got := serverListNames(t, proxyServer, "resources/list", "resources", "uri"); len(got) != 0 {
		t.Errorf("resources = %v, want none", got)
	}
	if got := serverResourceTemplateNames(t, proxyServer); len(got) != 0 {
		t.Errorf("resource templates = %v, want none", got)
	}
	if got := serverListNames(t, proxyServer, "prompts/list", "prompts", "name"); len(got) != 0 {
		t.Errorf("prompts = %v, want none", got)
	}
	if got := serverToolNames(t, proxyServer); !slices.Equal(got, []string{"alpha"}) {
		t.Errorf("tools = %v, want [alpha]", got)
	}
}

func TestToolFilterIsInheritedFromProxyOptions(t *testing.T) {
	t.Parallel()

	// A server with no toolFilter of its own inherits mcpProxy.options' one;
	// a server that sets one keeps it (no merging).
	dir := t.TempDir()
	path := dir + "/config.json"
	if err := os.WriteFile(path, []byte(`{
		"mcpProxy": {
			"baseURL": "http://127.0.0.1:9090",
			"addr": ":9090",
			"name": "proxy",
			"version": "1.0.0",
			"type": "streamable-http",
			"options": {"toolFilter": {"mode": "block", "list": ["blocked"]}}
		},
		"mcpServers": {
			"inherits": {"command": "/bin/true"},
			"own": {"command": "/bin/true", "options": {"toolFilter": {"mode": "block", "list": ["other"]}}}
		}
	}`), 0600); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(path, config.LoadOptions{ExpandEnv: true, HTTPTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	inherits := cfg.Servers["inherits"]
	if inherits == nil || inherits.Options == nil || inherits.Options.ToolFilter == nil {
		t.Fatal("server without a toolFilter should inherit mcpProxy.options.toolFilter")
	}
	if got := toolFilterFunc("inherits", inherits.Options)("blocked"); got {
		t.Error("inherited block list must block the listed tool")
	}

	own := cfg.Servers["own"]
	if own == nil || own.Options == nil || own.Options.ToolFilter == nil {
		t.Fatal("per-server toolFilter should survive load")
	}
	if got := toolFilterFunc("own", own.Options)("blocked"); !got {
		t.Error("a server's own filter replaces the inherited one, so 'blocked' stays exposed")
	}
	if got := toolFilterFunc("own", own.Options)("other"); got {
		t.Error("the server's own block list must block the listed tool")
	}
}
