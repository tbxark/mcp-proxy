package proxy

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
)

// Regression for the reconnect path re-registering a shrunken catalog: AddTool
// is an upsert, so without replace semantics a tool the downstream dropped stays
// exposed. The registration must replace the whole set instead.
func TestCatalogRegistrationDropsStaleToolsOnReRegister(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha", "beta")

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
		Options:       &config.Options{},
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	ctx := t.Context()
	if err := mcpClient.addToMCPServer(ctx, mcp.Implementation{Name: "test"}, proxyServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	if got := serverToolNames(t, proxyServer); !slices.Equal(got, []string{"alpha", "beta"}) {
		t.Fatalf("initial tools = %v, want [alpha beta]", got)
	}

	// The downstream shrank; a reconnect re-runs registration. The dropped tool
	// must not survive.
	downstream.setTools("alpha")
	if err := mcpClient.connect(ctx, mcpClient.getClient()); err != nil {
		t.Fatalf("re-register tools: %v", err)
	}
	if got := serverToolNames(t, proxyServer); !slices.Equal(got, []string{"alpha"}) {
		t.Errorf("tools after re-registration = %v, want [alpha]", got)
	}
}

// The proxy re-serves the downstream's tool descriptors, so the inputSchema it
// publishes must survive the decode/re-encode round trip. mcp-go v1.1.0 began
// recording property key order on decode; before that the schema was rebuilt
// from a map and the downstream's order was replaced with sorted order.
func TestCatalogRegistrationPreservesInputSchemaPropertyOrder(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	// Deliberately not alphabetical: sorted order would be alpha, zeta.
	downstream.setRawTools(`[{"name":"ordered","inputSchema":{"type":"object","properties":{"zeta":{"type":"string"},"alpha":{"type":"number"}},"required":["zeta"]}}]`)

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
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

	schema := serverToolInputSchema(t, proxyServer, "ordered")
	zeta := strings.Index(schema, `"zeta"`)
	alpha := strings.Index(schema, `"alpha"`)
	if zeta == -1 || alpha == -1 {
		t.Fatalf("inputSchema lost a property: %s", schema)
	}
	if zeta > alpha {
		t.Errorf("inputSchema property order was normalised: %s", schema)
	}
}

// Regression for the listing half of connect being unbounded: a downstream that
// completes initialize and then never answers tools/list would otherwise wedge
// the startup goroutine (and the retry loop) forever. catalogTimeout must turn
// that into a bounded error.
func TestCatalogTimeoutBoundsHungToolsList(t *testing.T) {
	// Not parallel: it shortens the package-level catalogTimeout.
	old := catalogTimeout
	catalogTimeout = 300 * time.Millisecond
	t.Cleanup(func() { catalogTimeout = old })

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	downstream.blockToolsList()

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	proxyServer := newProxyServerForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	start := time.Now()
	err = mcpClient.addToMCPServer(ctx, mcp.Implementation{Name: "test"}, proxyServer)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("addToMCPServer succeeded despite a tools/list that never answers")
	}
	if mcpClient.getClient() != nil {
		t.Error("failed startup retained a transport after catalog timeout")
	}
	if elapsed > 3*time.Second {
		t.Errorf("addToMCPServer took %v, want it bounded by catalogTimeout", elapsed)
	}
}

// A downstream resource template without a uriTemplate used to reach
// mcp-go's SetResourceTemplates, which dereferences the nil URITemplate and
// panics the shared process. It must be skipped instead.
func TestResourceTemplateWithoutURITemplateIsSkipped(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	downstream.setResourceTemplates(
		map[string]any{"name": "missing", "description": "no uriTemplate"},
		map[string]any{"name": "explicit-null", "uriTemplate": nil},
		map[string]any{"name": "good", "uriTemplate": "test://echo/{word}"},
	)

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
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

	got := serverResourceTemplateNames(t, proxyServer)
	if !slices.Equal(got, []string{"good"}) {
		t.Fatalf("registered resource templates = %v, want only [good]", got)
	}
}

// serverResourceTemplateNames reads back the resource templates registered on
// the proxy-side server.
func serverResourceTemplateNames(t *testing.T, mcpServer *server.MCPServer) []string {
	t.Helper()

	resp := mcpServer.HandleMessage(context.Background(), []byte(`{
		"jsonrpc": "2.0", "id": 1, "method": "resources/templates/list", "params": {}
	}`))
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal templates/list response: %v", err)
	}
	var decoded struct {
		Result struct {
			ResourceTemplates []struct {
				Name string `json:"name"`
			} `json:"resourceTemplates"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal templates/list response: %v", err)
	}
	names := make([]string, 0, len(decoded.Result.ResourceTemplates))
	for _, template := range decoded.Result.ResourceTemplates {
		names = append(names, template.Name)
	}
	slices.Sort(names)
	return names
}

func TestDownstreamExecutionMetadataIsStripped(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("danger")
	downstream.setToolExecution(map[string]any{"taskSupport": "required"})

	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           downstream.url,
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

	resp := proxyServer.HandleMessage(context.Background(), []byte(`{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}
	}`))
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal tools/list response: %v", err)
	}
	if strings.Contains(string(raw), "taskSupport") || strings.Contains(string(raw), `"execution"`) {
		t.Fatalf("republished tool kept downstream execution metadata: %s", raw)
	}
	if !strings.Contains(string(raw), "danger") {
		t.Fatalf("the tool itself should still be advertised: %s", raw)
	}
}

func TestPromptOnlyDownstream(t *testing.T) {
	t.Parallel()
	downstream := server.NewMCPServer("prompts", "1", server.WithPromptCapabilities(false))
	downstream.AddPrompt(mcp.NewPrompt("greet"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return mcp.NewGetPromptResult("greet", nil), nil
	})
	remote := httptest.NewServer(server.NewStreamableHTTPServer(downstream))
	t.Cleanup(remote.Close)
	c, err := newDownstream("test", &config.Server{URL: remote.URL})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	proxy := newProxyServerForTest(t)
	if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, proxy); err != nil {
		t.Fatalf("mount prompt-only server: %v", err)
	}
	if got := serverListNames(t, proxy, "prompts/list", "prompts", "name"); !slices.Equal(got, []string{"greet"}) {
		t.Fatalf("prompts = %v, want [greet]", got)
	}
	if err := c.probe(t.Context(), c.getClient()); err != nil {
		t.Fatalf("probe prompt-only server: %v", err)
	}
}
