package e2e

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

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

// Bypass the SDK's automatic input loop so that every retry or question
// observed by these tests must have crossed the proxy.
func inputCaller(t *testing.T, p *proxy, version string) (*client.Client, *mcp.InitializeResult) {
	t.Helper()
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
	var init mcp.InitializeRequest
	init.Params.ProtocolVersion = version
	result, err := c.Initialize(ctx, init)
	if err != nil {
		t.Fatal(err)
	}
	if c.ProtocolVersion() != version {
		t.Fatalf("negotiated %s, expected %s", c.ProtocolVersion(), version)
	}
	return c, result
}

func TestLegacyCallerThroughModernDownstream(t *testing.T) {
	skipShort(t)
	t.Parallel()

	const instructions = "Pick a workspace before opening a file."
	s := server.NewMCPServer("modern", "1", server.WithInstructions(instructions))
	var busyCalls, questions atomic.Int32
	s.AddTool(mcp.NewTool("busy"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		busyCalls.Add(1)
		return server.NewInputRequestBuilder("retry").ToolResult(), nil
	})
	s.AddTool(mcp.NewTool("ask"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		questions.Add(1)
		return server.NewInputRequestBuilder("question").Roots("workspace").ToolResult(), nil
	})
	s.AddPrompt(mcp.NewPrompt("later"), func(_ context.Context, r mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		if r.Params.RequestState == "resume" {
			return mcp.NewGetPromptResult("done", nil), nil
		}
		return server.NewInputRequestBuilder("resume").PromptResult(), nil
	})
	downstream := httptest.NewServer(server.NewStreamableHTTPServer(s))
	t.Cleanup(downstream.Close)
	config, addr := remoteConfig(t, "streamable-http", downstream.URL+"/mcp")
	p := startProxy(t, config, addr)
	c, init := inputCaller(t, p, mcp.ProtocolVersion20251125)
	if init.Instructions != instructions {
		t.Fatalf("lost downstream instructions: %q", init.Instructions)
	}
	if _, err := callTool(t, c, "busy", nil); err == nil || !strings.Contains(err.Error(), "downstream is busy") || busyCalls.Load() != 3 {
		t.Errorf("expected three attempts, got %d and %v", busyCalls.Load(), err)
	}
	if _, err := callTool(t, c, "ask", nil); err == nil || !strings.Contains(err.Error(), "cannot be forwarded") || questions.Load() != 1 {
		t.Errorf("expected unsupported question without retry, got %d calls and %v", questions.Load(), err)
	}
	var req mcp.GetPromptRequest
	req.Params.Name = "later"
	got, err := c.GetPrompt(testContext(t), req)
	if err != nil || got.Description != "done" {
		t.Fatalf("proxy did not resume the prompt with its requestState: %+v, %v", got, err)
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
		caps := req.Params.Meta.ClientCapabilities()
		if caps == nil || caps.Sampling == nil || caps.Roots == nil || caps.Roots.ListChanged {
			return nil, fmt.Errorf("expected sampling and roots without change notifications")
		}
		if sample := server.SamplingResponse(req.Params.InputResponses, "choice"); sample != nil {
			roots := server.RootsResponse(req.Params.InputResponses, "workspace")
			if roots == nil || len(roots.Roots) != 1 {
				return nil, fmt.Errorf("missing roots answer")
			}
			text := req.Params.RequestState + "/" + sample.Model + "/" + roots.Roots[0].URI
			return mcp.NewGetPromptResult("chosen", []mcp.PromptMessage{mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent(text))}), nil
		}
		return server.NewInputRequestBuilder("prompt").Sample("choice", mcp.CreateMessageParams{MaxTokens: 8}).Roots("workspace").PromptResult(), nil
	})
	downstream := serveOnAddr(t, freeAddr(t), server.NewStreamableHTTPServer(s, server.WithStateLess(true)))
	config, addr := remoteConfig(t, "streamable-http", downstream.URL+"/mcp")
	p := startProxy(t, config, addr)
	c, _ := inputCaller(t, p, mcp.ProtocolVersion20260728)
	ctx := testContext(t)
	capable := client.WithRequestClientCapabilities(ctx, mcp.ClientCapabilities{
		Elicitation: &mcp.ElicitationCapability{}, Sampling: &mcp.SamplingCapability{},
		Roots: &struct {
			ListChanged bool `json:"listChanged,omitempty"`
		}{ListChanged: true},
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
	if err != nil || !result.NeedsInput() || result.RequestState != "prompt" || result.InputRequests["choice"].Method != mcp.MethodSamplingCreateMessage || result.InputRequests["workspace"].Method != mcp.MethodListRoots {
		t.Fatalf("expected prompt input request, got %+v, %v", result, err)
	}
	prompt.Params.RequestState = result.RequestState
	prompt.Params.InputResponses = mcp.InputResponses{
		"choice":    mcp.NewSamplingInputResponse(mcp.CreateMessageResult{Model: "local", SamplingMessage: mcp.SamplingMessage{Role: mcp.RoleAssistant, Content: mcp.NewTextContent("sample")}}),
		"workspace": mcp.NewRootsInputResponse(mcp.ListRootsResult{Roots: []mcp.Root{{URI: "file:///workspace"}}}),
	}
	complete, err := c.GetPrompt(capable, prompt)
	if err != nil || complete.NeedsInput() || len(complete.Messages) != 1 {
		t.Fatalf("resumed prompt: %+v, %v", complete, err)
	}
	if text, ok := mcp.AsTextContent(complete.Messages[0].Content); !ok || text.Text != "prompt/local/file:///workspace" {
		t.Errorf("prompt lost answers or state: %+v", complete.Messages[0])
	}
}
