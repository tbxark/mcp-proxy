package proxy

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
)

func TestMain(m *testing.M) {
	// httptest.Server.Close calls CloseIdleConnections on the process-wide
	// transport. A parallel test may still be receiving its bodyless 202
	// for notifications/initialized when that connection becomes idle.
	// Expose only RoundTrip and drain the pool once all tests finish.
	pool := http.DefaultTransport.(*http.Transport).Clone()
	defer pool.CloseIdleConnections()
	http.DefaultTransport = struct{ http.RoundTripper }{pool}
	m.Run()
}

// rawDownstream is a hand-written streamable-http MCP endpoint, so a test can
// control exactly when tools/list answers (or does not). The real mcp-go server
// always answers, which is why the listing-hang case cannot use it.
type rawDownstream struct {
	url              string
	mu               sync.Mutex
	tools            []string
	blockedToolsList func()

	// Optional descriptor/metadata controls. Zero values preserve the original
	// empty-catalog behaviour.
	toolExecution     map[string]any    // attached to every listed tool when set
	toolsRaw          json.RawMessage   // verbatim tools array; overrides tools when set
	resourceTemplates []map[string]any  // raw templates; []any{} when nil
	prompts           []string          // prompt names; none when nil
	resources         []string          // resource URIs; none when nil
	resourceNames     map[string]string // resource URI -> name; the URI when unset
	hangMethods       map[string]bool   // methods that accept and never answer

	// Skills extension controls; see skills_test.go.
	extensions       map[string]any   // capabilities.extensions on initialize when set
	skills           []map[string]any // answers skills/list and skills/get
	skillsErrorCode  int              // JSON-RPC error answered to skills/* when non-zero
	skillsNextCursor string           // nextCursor of skills/list when set
	skillsCursors    []string         // cursor of every skills/list received
	skillsMeta       *mcp.Meta        // metadata from the last skills request
	skillsCalls      int              // skills/* requests received

	server *httptest.Server
}

func newRawDownstream(t *testing.T) *rawDownstream {
	t.Helper()

	d := &rawDownstream{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		body, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()

		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				URI    string    `json:"uri"`
				Cursor string    `json:"cursor"`
				Meta   *mcp.Meta `json:"_meta"`
			} `json:"params"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			// A notification (e.g. notifications/initialized): accept it.
			w.WriteHeader(http.StatusAccepted)
			return
		}

		if strings.HasPrefix(req.Method, "skills/") {
			d.mu.Lock()
			d.skillsCalls++
			d.skillsMeta = req.Params.Meta
			if req.Method == "skills/list" {
				d.skillsCursors = append(d.skillsCursors, req.Params.Cursor)
			}
			d.mu.Unlock()
		}

		if d.shouldHang(req.Method) {
			<-r.Context().Done()
			return
		}

		writeResult := func(result any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  result,
			})
		}

		d.mu.Lock()
		extensions, skills := d.extensions, d.skills
		errorCode, nextCursor := d.skillsErrorCode, d.skillsNextCursor
		d.mu.Unlock()
		if errorCode != 0 && strings.HasPrefix(req.Method, "skills/") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": errorCode, "message": "downstream says no"},
			})
			return
		}

		switch req.Method {
		case "initialize":
			capabilities := map[string]any{}
			if extensions != nil {
				capabilities["extensions"] = extensions
			}
			writeResult(map[string]any{
				"protocolVersion": mcp.LATEST_PROTOCOL_VERSION,
				"capabilities":    capabilities,
				"serverInfo":      map[string]string{"name": "downstream", "version": "1"},
			})
		case "tools/list":
			d.mu.Lock()
			blocked := d.blockedToolsList
			names := slices.Clone(d.tools)
			execution := d.toolExecution
			rawTools := slices.Clone(d.toolsRaw)
			d.mu.Unlock()
			if blocked != nil {
				blocked()
				<-r.Context().Done()
				return
			}
			// A test that cares about key order needs verbatim JSON: encoding a
			// map would sort the property names and erase the thing under test.
			if rawTools != nil {
				writeResult(map[string]any{"tools": rawTools})
				return
			}
			tools := make([]map[string]any, 0, len(names))
			for _, name := range names {
				tool := map[string]any{
					"name":        name,
					"inputSchema": map[string]any{"type": "object"},
				}
				if execution != nil {
					tool["execution"] = execution
				}
				tools = append(tools, tool)
			}
			writeResult(map[string]any{"tools": tools})
		case "prompts/list":
			d.mu.Lock()
			names := slices.Clone(d.prompts)
			d.mu.Unlock()
			prompts := make([]map[string]any, 0, len(names))
			for _, name := range names {
				prompts = append(prompts, map[string]any{"name": name})
			}
			writeResult(map[string]any{"prompts": prompts})
		case "resources/list":
			d.mu.Lock()
			uris := slices.Clone(d.resources)
			names := maps.Clone(d.resourceNames)
			d.mu.Unlock()
			resources := make([]map[string]any, 0, len(uris))
			for _, uri := range uris {
				name := uri
				if named, ok := names[uri]; ok {
					name = named
				}
				resources = append(resources, map[string]any{"uri": uri, "name": name})
			}
			writeResult(map[string]any{"resources": resources})
		case "resources/read":
			// Echo the URI back, so a test can tell a forwarded read from one the
			// proxy refused.
			writeResult(map[string]any{"contents": []map[string]any{{"uri": req.Params.URI, "text": "read " + req.Params.URI}}})
		case "resources/templates/list":
			d.mu.Lock()
			templates := d.resourceTemplates
			d.mu.Unlock()
			if templates == nil {
				templates = []map[string]any{}
			}
			writeResult(map[string]any{"resourceTemplates": templates})
		case "skills/list":
			if skills == nil {
				writeResult(map[string]any{})
				return
			}
			result := map[string]any{"skills": skills}
			if nextCursor != "" {
				result["nextCursor"] = nextCursor
			}
			writeResult(result)
		case "skills/get":
			for _, skill := range skills {
				if skill["uri"] == req.Params.URI {
					writeResult(map[string]any{"skill": skill})
					return
				}
			}
			writeResult(map[string]any{})
		default:
			writeResult(map[string]any{})
		}
	})
	s := httptest.NewServer(handler)
	t.Cleanup(s.Close)
	d.url = s.URL
	d.server = s
	return d
}

func (d *rawDownstream) shouldHang(method string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.hangMethods[method]
}

func (d *rawDownstream) setTools(names ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.tools = slices.Clone(names)
}

// setRawTools replaces the tools/list payload with raw JSON, so a test can
// control key order (and anything else an encoded map would normalise).
func (d *rawDownstream) setRawTools(raw string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.toolsRaw = json.RawMessage(raw)
}

func (d *rawDownstream) setPrompts(names ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prompts = slices.Clone(names)
}

func (d *rawDownstream) setResources(uris ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resources = slices.Clone(uris)
}

func (d *rawDownstream) setResourceName(uri, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.resourceNames == nil {
		d.resourceNames = make(map[string]string)
	}
	d.resourceNames[uri] = name
}

func (d *rawDownstream) setToolExecution(execution map[string]any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.toolExecution = execution
}

func (d *rawDownstream) setResourceTemplates(templates ...map[string]any) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.resourceTemplates = slices.Clone(templates)
}

func (d *rawDownstream) hangMethodsNamed(methods ...string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hangMethods = make(map[string]bool, len(methods))
	for _, method := range methods {
		d.hangMethods[method] = true
	}
}

// blockToolsList signals the first blocked call and holds all subsequent
// tools/list requests until their contexts are cancelled.
func (d *rawDownstream) blockToolsList() <-chan struct{} {
	d.mu.Lock()
	defer d.mu.Unlock()
	started := make(chan struct{})
	d.blockedToolsList = sync.OnceFunc(func() { close(started) })
	return started
}

// close shuts the fake downstream down, so a test can observe how a transport
// failure is reported (the URL in the error includes any configured query).
func (d *rawDownstream) close() {
	d.mu.Lock()
	server := d.server
	d.mu.Unlock()
	if server != nil {
		server.Close()
	}
}

// serverToolNames reads back the tools registered on the proxy-side server.
func serverToolNames(t *testing.T, mcpServer *server.MCPServer) []string {
	t.Helper()

	resp := mcpServer.HandleMessage(context.Background(), []byte(`{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}
	}`))
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal tools/list response: %v", err)
	}
	var decoded struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal tools/list response: %v", err)
	}
	names := make([]string, 0, len(decoded.Result.Tools))
	for _, tool := range decoded.Result.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// serverToolInputSchema reads back the raw inputSchema the proxy-side server
// serves for a tool. It stays raw because a decoded map would lose the property
// key order this is meant to inspect.
func serverToolInputSchema(t *testing.T, mcpServer *server.MCPServer, toolName string) string {
	t.Helper()

	resp := mcpServer.HandleMessage(context.Background(), []byte(`{
		"jsonrpc": "2.0", "id": 1, "method": "tools/list", "params": {}
	}`))
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatalf("marshal tools/list response: %v", err)
	}
	var decoded struct {
		Result struct {
			Tools []struct {
				Name        string          `json:"name"`
				InputSchema json.RawMessage `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal tools/list response: %v", err)
	}
	for _, tool := range decoded.Result.Tools {
		if tool.Name == toolName {
			return string(tool.InputSchema)
		}
	}
	t.Fatalf("tool %q not registered on proxy server", toolName)
	return ""
}

func newProxyServerForTest(t *testing.T) *server.MCPServer {
	t.Helper()

	proxyServer, err := newRoute("test", &config.Proxy{
		Type:    config.ProxyStreamableHTTP,
		Version: "1",
		BaseURL: "http://localhost:9090",
	})
	if err != nil {
		t.Fatalf("newRoute: %v", err)
	}
	return proxyServer.mcpServer
}
