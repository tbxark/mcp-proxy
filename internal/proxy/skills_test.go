package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/tbxark/optional-go"

	"github.com/tbxark/mcp-proxy/internal/config"
)

const skillURI = "skill://demo-skill/SKILL.md"

func skillFixture() map[string]any {
	return map[string]any{
		"uri":         skillURI,
		"frontmatter": map[string]any{"name": "demo-skill", "description": "An invented skill"},
		"resources": []any{map[string]any{
			"uri":    skillURI,
			"digest": "sha256:" + strings.Repeat("a", 64),
			"size":   12,
		}},
	}
}

func newSkillsDownstream(t *testing.T) *rawDownstream {
	t.Helper()
	d := newRawDownstream(t)
	d.extensions = map[string]any{mcp.ExtensionSkills: map[string]any{"directoryRead": true}}
	d.skills = []map[string]any{skillFixture()}
	return d
}

type skillsProxy struct {
	client *downstream
	route  *route
	url    string // the mounted MCP endpoint
}

// newSkillsProxy connects a route to the downstream and mounts it the way the daemon does,
// so the tests run against the real middleware chain.
func newSkillsProxy(t *testing.T, downstreamURL string, conf config.Server) skillsProxy {
	t.Helper()

	conf.TransportType = config.TransportStreamableHTTP
	conf.URL = downstreamURL
	c, err := newDownstream("test", &conf)
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	proxyConf := &config.Proxy{Type: config.ProxyStreamableHTTP, Version: "1", BaseURL: "http://localhost:9090"}
	r, err := newRoute("test", proxyConf)
	if err != nil {
		t.Fatalf("newRoute: %v", err)
	}
	if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "proxy", Version: "1"}, r.mcpServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	base, err := url.Parse(proxyConf.BaseURL)
	if err != nil {
		t.Fatal(err)
	}
	daemon := &daemon{
		cfg:     &config.Config{Proxy: proxyConf},
		baseURL: base,
		mux:     http.NewServeMux(),
		clients: map[string]*downstream{},
	}
	daemon.mount("test", r, c)
	s := httptest.NewServer(daemon.mux)
	t.Cleanup(s.Close)
	return skillsProxy{client: c, route: r, url: s.URL + "/test/"}
}

// skillsBody builds a modern request body. id is raw JSON; empty omits it.
func skillsBody(id, method, version string, params map[string]any) string {
	p := map[string]any{"_meta": map[string]any{
		mcp.MetaKeyProtocolVersion:    version,
		mcp.MetaKeyClientInfo:         map[string]any{"name": "t", "version": "0"},
		mcp.MetaKeyClientCapabilities: map[string]any{},
	}}
	maps.Copy(p, params)
	msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": p}
	if id != "" {
		msg["id"] = json.RawMessage(id)
	}
	raw, _ := json.Marshal(msg)
	return string(raw)
}

type skillsReply struct {
	status      int
	contentType string
	ID          json.RawMessage `json:"id"`
	Result      struct {
		Capabilities mcp.ServerCapabilities `json:"capabilities"`
		ResultType   string                 `json:"resultType"`
		TTLMs        json.RawMessage        `json:"ttlMs"`
		CacheScope   string                 `json:"cacheScope"`
		NextCursor   string                 `json:"nextCursor"`
		Skills       []map[string]any
		Skill        map[string]any
	} `json:"result"`
	Error *struct {
		Code    int                                `json:"code"`
		Message string                             `json:"message"`
		Data    mcp.UnsupportedProtocolVersionData `json:"data"`
	} `json:"error"`
}

func postRaw(t *testing.T, endpoint, method, version, body string) skillsReply {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(mcp.HeaderMethod, method)
	req.Header.Set(mcp.HeaderProtocolVersion, version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	reply := skillsReply{status: resp.StatusCode, contentType: resp.Header.Get("Content-Type")}
	if resp.StatusCode != http.StatusUnauthorized {
		if err := json.Unmarshal(raw, &reply); err != nil {
			t.Fatalf("status %d, body %q: %v", resp.StatusCode, raw, err)
		}
	}
	return reply
}

func postSkills(t *testing.T, endpoint, method string, params map[string]any) skillsReply {
	t.Helper()
	const version = mcp.ProtocolVersion20260728
	return postRaw(t, endpoint, method, version, skillsBody("1", method, version, params))
}

func wantError(t *testing.T, reply skillsReply, status, code int) {
	t.Helper()
	if reply.status != status || reply.Error == nil || reply.Error.Code != code {
		t.Fatalf("status = %d, error = %+v; want status %d, code %d", reply.status, reply.Error, status, code)
	}
}

func assertSameJSON(t *testing.T, got, want any) {
	t.Helper()
	g, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	w, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(g, w) {
		t.Fatalf("got %s, want %s", g, w)
	}
}

func proxyExtensions(t *testing.T, p skillsProxy) map[string]any {
	t.Helper()
	reply := postSkills(t, p.url, "server/discover", nil)
	if reply.status != http.StatusOK || reply.Error != nil || reply.Result.Capabilities.Tools == nil {
		t.Fatalf("server/discover: status %d, result %+v, error %+v", reply.status, reply.Result, reply.Error)
	}
	return reply.Result.Capabilities.Extensions
}

func TestSkillsDiscoveryTracksDownstream(t *testing.T) {
	t.Parallel()
	d := newSkillsDownstream(t)
	p := newSkillsProxy(t, d.url, config.Server{})
	want := map[string]any{mcp.ExtensionSkills: map[string]any{}}
	assertSameJSON(t, proxyExtensions(t, p), want)

	// Legacy clients can't send the modern requests the middleware requires.
	msg := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"0"}}}`)
	raw, err := json.Marshal(p.route.mcpServer.HandleMessage(t.Context(), msg))
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Result *mcp.InitializeResult }
	if err := json.Unmarshal(raw, &out); err != nil || out.Result == nil || len(out.Result.Capabilities.Extensions) != 0 {
		t.Fatalf("unexpected legacy capabilities: %s, error %v", raw, err)
	}

	for _, extensions := range []map[string]any{nil, want} {
		d.mu.Lock()
		d.extensions = extensions
		d.mu.Unlock()
		if err := p.client.connect(t.Context(), p.client.getClient()); err != nil {
			t.Fatal(err)
		}
		assertSameJSON(t, proxyExtensions(t, p), extensions)
		if extensions == nil {
			wantError(t, postSkills(t, p.url, "skills/list", nil), http.StatusNotFound, mcp.METHOD_NOT_FOUND)
		}
	}
}

func TestSkillsNotDeclaredWithoutDownstreamSupport(t *testing.T) {
	t.Parallel()
	d := newRawDownstream(t)
	p := newSkillsProxy(t, d.url, config.Server{})

	if extensions := proxyExtensions(t, p); len(extensions) != 0 {
		t.Fatalf("extensions = %v, want none", extensions)
	}
	wantError(t, postSkills(t, p.url, "skills/list", nil), http.StatusNotFound, mcp.METHOD_NOT_FOUND)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.skillsCalls != 0 {
		t.Fatalf("downstream got %d skills calls", d.skillsCalls)
	}
}

func TestSkillsListForwardsEntriesAndEnvelope(t *testing.T) {
	t.Parallel()
	p := newSkillsProxy(t, newSkillsDownstream(t).url, config.Server{})

	for _, id := range []string{`"abc"`, `7`} {
		const version = mcp.ProtocolVersion20260728
		reply := postRaw(t, p.url, "skills/list", version, skillsBody(id, "skills/list", version, nil))
		if reply.status != http.StatusOK || reply.Error != nil || reply.contentType != "application/json" {
			t.Fatalf("status = %d, type = %q, error = %+v", reply.status, reply.contentType, reply.Error)
		}
		if string(reply.ID) != id {
			t.Fatalf("id = %s, want %s", reply.ID, id)
		}
		assertSameJSON(t, reply.Result.Skills, []map[string]any{skillFixture()})
		if reply.Result.ResultType != "complete" || string(reply.Result.TTLMs) != "0" || reply.Result.CacheScope != "private" {
			t.Fatalf("resultType = %q, ttlMs = %s, cacheScope = %q", reply.Result.ResultType, reply.Result.TTLMs, reply.Result.CacheScope)
		}
	}
}

func TestSkillsResponseKeepsIDBytes(t *testing.T) {
	t.Parallel()
	p := newSkillsProxy(t, newSkillsDownstream(t).url, config.Server{})

	// skillsBody would escape these characters, so splice the id in afterwards.
	const id, version = `"a<b&c>"`, mcp.ProtocolVersion20260728
	body := strings.Replace(skillsBody("1", "skills/list", version, nil), `"id":1`, `"id":`+id, 1)
	reply := postRaw(t, p.url, "skills/list", version, body)
	if string(reply.ID) != id {
		t.Fatalf("id = %s, want %s", reply.ID, id)
	}
}

// Not parallel: it replaces the default logger.
func TestSkillsFailureIsLogged(t *testing.T) {
	d := newSkillsDownstream(t)
	d.skillsErrorCode = -32000
	p := newSkillsProxy(t, d.url, config.Server{})

	var logs bytes.Buffer
	previous, output, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() {
		slog.SetDefault(previous)
		log.SetOutput(output)
		log.SetFlags(flags)
	})

	wantError(t, postSkills(t, p.url, "skills/list", nil), http.StatusOK, mcp.INTERNAL_ERROR)
	for _, want := range []string{"level=WARN", `msg="Skills request failed"`, "client=test", "method=skills/list", "err="} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q: %q", want, logs.String())
		}
	}
}

func TestSkillsListForwardsCursor(t *testing.T) {
	t.Parallel()
	d := newSkillsDownstream(t)
	d.skillsNextCursor = "page-3"
	p := newSkillsProxy(t, d.url, config.Server{})

	reply := postSkills(t, p.url, "skills/list", map[string]any{"cursor": "page-2"})
	if reply.Result.NextCursor != "page-3" {
		t.Fatalf("nextCursor = %q, error = %+v", reply.Result.NextCursor, reply.Error)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !slices.Equal(d.skillsCursors, []string{"page-2"}) {
		t.Fatalf("downstream cursors = %q", d.skillsCursors)
	}
}

func TestSkillsGet(t *testing.T) {
	t.Parallel()
	p := newSkillsProxy(t, newSkillsDownstream(t).url, config.Server{})

	reply := postSkills(t, p.url, "skills/get", map[string]any{"uri": skillURI})
	if reply.status != http.StatusOK || reply.Error != nil || reply.Result.ResultType != "complete" {
		t.Fatalf("status = %d, error = %+v", reply.status, reply.Error)
	}
	assertSameJSON(t, reply.Result.Skill, skillFixture())
	if string(reply.Result.TTLMs) != "0" || reply.Result.CacheScope != "private" {
		t.Fatalf("ttlMs = %s, cacheScope = %q", reply.Result.TTLMs, reply.Result.CacheScope)
	}

	wantError(t, postSkills(t, p.url, "skills/get", nil), http.StatusBadRequest, mcp.INVALID_PARAMS)
}

func TestSkillsResourceFilter(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		mode    config.FilterMode
		key     string
		visible bool
	}{
		{config.FilterAllow, "demo-skill", true},
		{config.FilterAllow, skillURI, true},
		{config.FilterAllow, "other", false},
		{config.FilterBlock, "other", true},
		{config.FilterBlock, "demo-skill", false},
		{config.FilterBlock, "resource-alias", false},
		{config.FilterBlock, "SKILL://DEMO-SKILL/%53KILL.md", false},
		{config.FilterBlock, "skill://demo-skill/helper.txt", false},
	} {
		t.Run(string(tt.mode)+"/"+tt.key, func(t *testing.T) {
			d := newSkillsDownstream(t)
			d.setResources(skillURI)
			d.setResourceName(skillURI, "resource-alias")
			d.skillsNextCursor = "more"
			entry := d.skills[0]
			entry["resources"] = append(entry["resources"].([]any), map[string]any{
				"uri": "skill://demo-skill/helper.txt", "size": 2, "digest": "sha256:" + strings.Repeat("b", 64),
			})
			opts := &config.Options{ResourceFilter: &config.Filter{Mode: tt.mode, List: []string{tt.key}}}
			p := newSkillsProxy(t, d.url, config.Server{Options: opts})
			get := postSkills(t, p.url, "skills/get", map[string]any{"uri": skillURI})
			list := postSkills(t, p.url, "skills/list", nil)
			if list.status != http.StatusOK || list.Error != nil || list.Result.NextCursor != "more" {
				t.Fatalf("filtered page: %+v", list)
			}
			if !tt.visible {
				assertSameJSON(t, list.Result.Skills, []map[string]any{})
				wantError(t, get, http.StatusOK, mcp.RESOURCE_NOT_FOUND)
				// A blocked supporting file is known only once the manifest arrives.
				d.mu.Lock()
				defer d.mu.Unlock()
				if tt.key != "skill://demo-skill/helper.txt" && d.skillsCalls != 1 {
					t.Fatalf("blocked skills/get reached the downstream (%d total calls)", d.skillsCalls)
				}
				return
			}
			assertSameJSON(t, list.Result.Skills, []map[string]any{entry})
			if get.status != http.StatusOK || get.Error != nil {
				t.Fatalf("get: %+v", get)
			}
			assertSameJSON(t, get.Result.Skill, entry)
		})
	}
}

func TestSkillsSessionRecovery(t *testing.T) {
	t.Parallel()
	for _, method := range []string{"skills/get", "skills/list"} {
		t.Run(method, func(t *testing.T) {
			d := newSessionDownstream(t)
			opts := &config.Options{AutoReconnect: optional.NewField(true), PingInterval: config.Duration(time.Hour)}
			p := newSkillsProxy(t, d.url, config.Server{Options: opts})
			d.restart()
			var params map[string]any
			if method == "skills/get" {
				params = map[string]any{"uri": skillURI}
			}
			reply := postSkills(t, p.url, method, params)
			if reply.status != http.StatusOK || reply.Error != nil {
				t.Fatalf("reply after restart: %+v", reply)
			}
			if method == "skills/get" {
				assertSameJSON(t, reply.Result.Skill, skillFixture())
			} else {
				assertSameJSON(t, reply.Result.Skills, []map[string]any{skillFixture()})
			}
			if inits, _ := d.counts(); inits != 2 {
				t.Fatalf("initializations = %d, want 2", inits)
			}
		})
	}
}

func TestSkillsUnsupportedVersion(t *testing.T) {
	t.Parallel()
	p := newSkillsProxy(t, newSkillsDownstream(t).url, config.Server{})
	const version = "2099-01-01"
	reply := postRaw(t, p.url, "skills/list", version, skillsBody("42", "skills/list", version, nil))
	wantError(t, reply, http.StatusBadRequest, mcp.UNSUPPORTED_PROTOCOL_VERSION)
	if string(reply.ID) != "42" || reply.Error.Data.Requested != version || !slices.Contains(reply.Error.Data.Supported, mcp.ProtocolVersion20260728) {
		t.Fatalf("version negotiation: id %s, error %+v", reply.ID, reply.Error)
	}
}

func TestSkillsMiddlewareErrors(t *testing.T) {
	t.Parallel()
	d := newSkillsDownstream(t)
	p := newSkillsProxy(t, d.url, config.Server{})

	const version = mcp.ProtocolVersion20260728
	list := skillsBody("1", "skills/list", version, nil)
	tests := []struct {
		name           string
		body           string
		version        string
		downstreamCode int
		status, code   int
	}{
		{name: "body over 64 KiB", body: list + strings.Repeat(" ", 64<<10), status: 413, code: mcp.INVALID_REQUEST},
		{name: "not JSON", body: "{nope", status: 400, code: mcp.PARSE_ERROR},
		{name: "no id", body: skillsBody("", "skills/list", version, nil), status: 400, code: mcp.INVALID_REQUEST},
		{name: "null id", body: skillsBody("null", "skills/list", version, nil), status: 400, code: mcp.INVALID_REQUEST},
		{name: "method mismatch", body: skillsBody("1", "skills/get", version, nil), status: 400, code: mcp.HEADER_MISMATCH},
		{name: "version mismatch", body: skillsBody("1", "skills/list", "2025-06-18", nil), status: 400, code: mcp.HEADER_MISMATCH},
		{name: "version not modern", body: skillsBody("1", "skills/list", "2025-06-18", nil), version: "2025-06-18", status: 400, code: mcp.HEADER_MISMATCH},
		{name: "wrong jsonrpc", body: strings.Replace(list, `"2.0"`, `"1.0"`, 1), status: 400, code: mcp.INVALID_REQUEST},
		{name: "missing capabilities", body: strings.Replace(list, mcp.MetaKeyClientCapabilities, "unrelated", 1), status: 400, code: mcp.INVALID_PARAMS},
		{name: "downstream missing skill", body: list, downstreamCode: mcp.RESOURCE_NOT_FOUND, status: 200, code: mcp.RESOURCE_NOT_FOUND},
		{name: "downstream invalid params", body: list, downstreamCode: mcp.INVALID_PARAMS, status: 400, code: mcp.INVALID_PARAMS},
		{name: "downstream method not found", body: list, downstreamCode: mcp.METHOD_NOT_FOUND, status: 404, code: mcp.METHOD_NOT_FOUND},
		{name: "other downstream error", body: list, downstreamCode: -32000, status: 200, code: mcp.INTERNAL_ERROR},
	}
	// Subtests stay serial: they share the downstream's error code.
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d.mu.Lock()
			d.skillsErrorCode = tt.downstreamCode
			d.mu.Unlock()
			headerVersion := tt.version
			if headerVersion == "" {
				headerVersion = version
			}
			wantError(t, postRaw(t, p.url, "skills/list", headerVersion, tt.body), tt.status, tt.code)
		})
	}
}

func TestSkillsMiddlewarePassesOtherRequests(t *testing.T) {
	t.Parallel()
	p := newSkillsProxy(t, newSkillsDownstream(t).url, config.Server{})

	var got []byte
	handler := skillsMiddleware(p.client)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusTeapot)
	}))
	tests := []struct{ name, method, header, body string }{
		{"tools/list", http.MethodPost, "tools/list", `{"jsonrpc":"2.0", "id":1, "method":"tools/list"}`},
		{"GET", http.MethodGet, "skills/list", "  anything \n"},
		{"no Mcp-Method", http.MethodPost, "", `{"jsonrpc":"2.0", "id":1, "method":"skills/list"}`},
		{"large body", http.MethodPost, "tools/call", strings.Repeat("x", 70<<10)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got = nil
			req := httptest.NewRequest(tt.method, "/test/", strings.NewReader(tt.body))
			if tt.header != "" {
				req.Header.Set(mcp.HeaderMethod, tt.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusTeapot || string(got) != tt.body {
				t.Fatalf("status = %d, next read %d bytes, want %d", rec.Code, len(got), len(tt.body))
			}
		})
	}
}

func TestSkillsRequireAuth(t *testing.T) {
	t.Parallel()
	d := newSkillsDownstream(t)
	p := newSkillsProxy(t, d.url, config.Server{Options: &config.Options{AuthTokens: []string{"tok"}}})

	if reply := postSkills(t, p.url, "skills/list", nil); reply.status != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", reply.status)
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.skillsCalls != 0 {
		t.Fatalf("downstream got %d skills calls", d.skillsCalls)
	}
}

func TestSkillsAuthenticatedClient(t *testing.T) {
	t.Parallel()
	d := newSkillsDownstream(t)
	const uri = "skill://team/demo-skill/SKILL.md"
	d.skills[0]["uri"] = uri
	d.skills[0]["resources"] = "dynamic"
	d.setResources(uri)
	opts := &config.Options{
		AuthTokens:     []string{"tok"},
		ResourceFilter: &config.Filter{Mode: config.FilterAllow, List: []string{"demo-skill", uri}},
	}
	p := newSkillsProxy(t, d.url, config.Server{Options: opts})
	cl, err := client.NewStreamableHttpClient(p.url+"mcp", transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer tok"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cl.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := cl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	var init mcp.InitializeRequest
	init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	init.Params.ClientInfo = mcp.Implementation{Name: "caller", Version: "1"}
	res, err := cl.Initialize(ctx, init)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Capabilities.Extensions[mcp.ExtensionSkills]; !ok {
		t.Fatal("skills extension unavailable")
	}
	page, err := cl.ListSkills(ctx, mcp.ListSkillsRequest{})
	if err != nil || len(page.Skills) != 1 || page.Skills[0].URI != uri {
		t.Fatalf("skills/list: %+v, %v", page, err)
	}
	var get mcp.GetSkillRequest
	get.Params.URI = page.Skills[0].URI
	get.Params.Meta = mcp.NewMetaFromMap(map[string]any{"traceparent": "trace-1", mcp.MetaKeySubscriptionID: "caller-only"})
	result, err := cl.GetSkill(ctx, get)
	if err != nil || result.Skill.URI != uri || !result.Skill.Resources.Dynamic {
		t.Fatalf("skills/get: %+v, %v", result, err)
	}
	d.mu.Lock()
	meta := d.skillsMeta
	d.mu.Unlock()
	if meta.GetMetaField("traceparent") != "trace-1" || meta.SubscriptionID() != nil {
		t.Fatalf("downstream metadata = %+v", meta)
	}
	read, err := cl.ReadSkillResource(ctx, uri)
	if err != nil || len(read.Contents) != 1 {
		t.Fatalf("resources/read: %+v, %v", read, err)
	}
	if text, ok := mcp.AsTextResourceContents(read.Contents[0]); !ok || text.Text != "read "+uri {
		t.Fatalf("unexpected skill contents: %+v", read.Contents)
	}
}

func TestSkillsRequestTimeout(t *testing.T) {
	t.Parallel()
	d := newSkillsDownstream(t)
	d.hangMethodsNamed("skills/list")
	p := newSkillsProxy(t, d.url+"?key=SINK_SECRET", config.Server{Timeout: config.Duration(time.Second)})

	start := time.Now()
	reply := postSkills(t, p.url, "skills/list", nil)
	wantError(t, reply, http.StatusOK, mcp.INTERNAL_ERROR)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("answered after %s", elapsed)
	}
	if strings.Contains(reply.Error.Message, "SINK_SECRET") {
		t.Fatalf("error leaks the downstream URL: %q", reply.Error.Message)
	}
}
