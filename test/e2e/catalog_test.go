package e2e

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// The initial tools list is mandatory. A failed optional prompt listing
// should leave tools usable and recover on the next list_changed.
func TestCatalogDiscoveryFailures(t *testing.T) {
	skipShort(t)
	t.Parallel()

	s := newEchoMCPServer()
	server.WithPromptCapabilities(true)(s)
	handler := server.NewStreamableHTTPServer(s)
	var toolsReady, promptsReady atomic.Bool
	canceled := make(chan struct{}, 1)
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch mcp.MCPMethod(r.Header.Get(mcp.HeaderMethod)) {
		case mcp.MethodToolsList:
			if !toolsReady.Load() {
				_, _ = io.Copy(io.Discard, r.Body)
				<-r.Context().Done()
				select {
				case canceled <- struct{}{}:
				default:
				}
				return
			}
		case mcp.MethodPromptsList:
			if !promptsReady.Load() {
				http.Error(w, "prompts temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { remote.CloseClientConnections(); remote.Close() })
	path, addr := timedRemoteConfig(t, "streamable-http", remote.URL+"/mcp")
	p := launchProxy(t, path, addr)
	select {
	case <-canceled:
	case <-time.After(4 * time.Second):
		t.Fatalf("mandatory tools/list request did not time out\n%s", p.stderr.String())
	}
	p.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"unavailable"`)
	if got := p.get(t, "/remote/mcp"); got != http.StatusNotFound {
		t.Fatalf("route mounted before mandatory discovery: %d", got)
	}
	toolsReady.Store(true)
	p.waitForReady(t)
	p.waitForLog(t, "Failed to load optional catalog section", 1)
	c := p.connect(t, "streamable-http", "remote")
	if got := callToolText(t, c, "echo", map[string]any{"message": "up"}); got != "downstream:up" {
		t.Fatal(got)
	}
	promptsReady.Store(true)
	s.AddPrompt(mcp.NewPrompt("recovered"), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		return mcp.NewGetPromptResult("present", nil), nil
	})
	ctx := testContext(t)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		got, err := c.ListPrompts(ctx, mcp.ListPromptsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Prompts) == 1 && got.Prompts[0].Name == "recovered" {
			return
		}
	}
	t.Fatalf("optional catalog did not recover\n%s", p.stderr.String())
}

// Legacy peers accept ping. For modern prompt-only or resource-only peers
// a probe has to use the catalog they actually advertise.
func TestHealthProbeMatchesDownstream(t *testing.T) {
	skipShort(t)
	t.Parallel()
	for _, tc := range []struct {
		name string
		want mcp.MCPMethod
	}{
		{"legacy", "ping"},
		{"prompts only", mcp.MethodPromptsList},
		{"resources only", mcp.MethodResourcesList},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var ready atomic.Bool
			probed := make(chan mcp.MCPMethod, 1)
			hooks := &server.Hooks{}
			hooks.AddBeforeAny(func(_ context.Context, _ any, method mcp.MCPMethod, _ any) {
				if ready.Load() {
					select {
					case probed <- method:
					default:
					}
				}
			})
			s := server.NewMCPServer("single-section", "1", server.WithHooks(hooks))
			var options []server.StreamableHTTPOption
			switch tc.want {
			case mcp.MethodPromptsList:
				server.WithPromptCapabilities(false)(s)
			case mcp.MethodResourcesList:
				server.WithResourceCapabilities(false, false)(s)
			default:
				options = append(options, server.WithStreamableHTTPProtocolVersions(mcp.LegacyProtocolVersions()...))
			}
			remote := httptest.NewServer(server.NewStreamableHTTPServer(s, options...))
			t.Cleanup(remote.Close)
			config, addr := remoteConfig(t, "streamable-http", remote.URL+"/mcp")
			p := startProxy(t, config, addr)
			ready.Store(true)
			select {
			case got := <-probed:
				if got != tc.want {
					t.Fatalf("probe %s, want %s", got, tc.want)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("no %s probe\n%s", tc.want, p.stderr.String())
			}
			remote.CloseClientConnections()
			remote.Close()
			p.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"degraded"`)
		})
	}
}

// A normal RPC may finish before subscriptions/listen is established.
// Hold each subscription open just before the server activates it, so the
// updates in the gap cannot reach the proxy as ordinary notifications.
func TestCatalogChangesAcrossSubscriptionGaps(t *testing.T) {
	skipShort(t)
	t.Parallel()
	listening := make(chan chan struct{})
	hooks := &server.Hooks{}
	hooks.AddBeforeAny(func(ctx context.Context, _ any, method mcp.MCPMethod, _ any) {
		if method != mcp.MethodSubscriptionsListen {
			return
		}
		release := make(chan struct{})
		select {
		case listening <- release:
		case <-ctx.Done():
			return
		case <-t.Context().Done():
			return
		}
		select {
		case <-release:
		case <-ctx.Done():
		case <-t.Context().Done():
		}
	})
	await := func() chan struct{} {
		t.Helper()
		select {
		case release := <-listening:
			return release
		case <-time.After(6 * time.Second):
			t.Fatal("no subscription request")
		}
		return nil
	}
	s := server.NewMCPServer("catalog", "1", server.WithHooks(hooks),
		server.WithToolCapabilities(true), server.WithPromptCapabilities(true), server.WithResourceCapabilities(false, true))
	remote := httptest.NewServer(server.NewStreamableHTTPServer(s))
	t.Cleanup(func() { remote.CloseClientConnections(); remote.Close() })
	addr := freeAddr(t)
	path := writeConfig(t, fmt.Sprintf(`{
		"mcpProxy":{"addr":"%[1]s","baseURL":"http://%[1]s","name":"p","version":"1","options":{
			"toolFilter":{"mode":"allow","list":["added"]},
			"promptFilter":{"mode":"block","list":["hidden"]},
			"resourceFilter":{"mode":"block","list":["private"]}
		}},
		"mcpServers":{"live":{"url":"%[2]s/mcp"}}
	}`, addr, remote.URL))
	p := startProxy(t, path, addr)
	c := p.connect(t, "streamable-http", "live")
	ctx := testContext(t)
	release := await()
	for _, name := range []string{"added", "hidden"} {
		s.AddTool(mcp.NewTool(name), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(name), nil
		})
		s.AddPrompt(mcp.NewPrompt(name), func(context.Context, mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return mcp.NewGetPromptResult(name, []mcp.PromptMessage{mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent(name))}), nil
		})
	}
	read := func(_ context.Context, req mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
		return []mcp.ResourceContents{mcp.TextResourceContents{URI: req.Params.URI, Text: req.Params.URI}}, nil
	}
	s.AddResource(mcp.NewResource("test://catalog/public", "public"), read)
	s.AddResource(mcp.NewResource("test://catalog/hidden", "private"), read)
	s.AddResourceTemplate(mcp.NewResourceTemplate("test://catalog/{id}", "by-id"), read)
	close(release)

	waitCatalog := func(published bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			tools, err := c.ListTools(ctx, mcp.ListToolsRequest{})
			if err != nil {
				t.Fatal(err)
			}
			prompts, err := c.ListPrompts(ctx, mcp.ListPromptsRequest{})
			if err != nil {
				t.Fatal(err)
			}
			resources, err := c.ListResources(ctx, mcp.ListResourcesRequest{})
			if err != nil {
				t.Fatal(err)
			}
			templates, err := c.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
			if err != nil {
				t.Fatal(err)
			}
			if published && len(tools.Tools) == 1 && tools.Tools[0].Name == "added" &&
				len(prompts.Prompts) == 1 && prompts.Prompts[0].Name == "added" &&
				len(resources.Resources) == 1 && resources.Resources[0].URI == "test://catalog/public" &&
				len(templates.ResourceTemplates) == 1 && templates.ResourceTemplates[0].Name == "by-id" {
				return
			}
			if !published && len(tools.Tools)+len(prompts.Prompts)+len(resources.Resources)+len(templates.ResourceTemplates) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("catalog published=%v: tools=%d prompts=%d resources=%d templates=%d\n%s", published, len(tools.Tools), len(prompts.Prompts), len(resources.Resources), len(templates.ResourceTemplates), p.stderr.String())
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitCatalog(true)
	if got := callToolText(t, c, "added", nil); got != "added" {
		t.Fatal(got)
	}
	var prompt mcp.GetPromptRequest
	prompt.Params.Name = "added"
	if got, err := c.GetPrompt(ctx, prompt); err != nil || got.Description != "added" {
		t.Fatalf("new prompt = %+v, %v", got, err)
	}
	if got := readResourceText(t, c, "test://catalog/other"); got != "test://catalog/other" {
		t.Fatal(got)
	}
	var req mcp.ReadResourceRequest
	req.Params.URI = "test://catalog/hidden"
	if _, err := c.ReadResource(ctx, req); err == nil {
		t.Fatal("name-blocked resource was readable through the newly added template")
	}

	remote.CloseClientConnections()
	release = await()
	s.SetPrompts()
	s.SetResources()
	s.SetResourceTemplates()
	s.SetTools()
	close(release)
	waitCatalog(false)
	if got, err := callTool(t, c, "added", nil); err == nil && !got.IsError {
		t.Fatal("removed handler still callable")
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
			handler, suffix := newDownstreamHandler(transportType, mcpServer)
			downstream := httptest.NewServer(handler)
			downstreamURL := downstream.URL + suffix
			t.Cleanup(func() {
				downstream.CloseClientConnections()
				downstream.Close()
			})

			configPath, addr := remoteConfig(t, transportType, downstreamURL)
			proxy := startProxy(t, configPath, addr)
			mcpClient := proxy.connect(t, "streamable-http", "remote")

			ctx := testContext(t)
			toolNames := func() []string {
				listed, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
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
				time.Sleep(50 * time.Millisecond)
			}
			if got := callToolText(t, mcpClient, "added", nil); got != "new" {
				t.Fatalf("newly published tool returned %q", got)
			}
		})
	}
}
