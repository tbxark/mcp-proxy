package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/tbxark/optional-go"
)

const (
	modernEra = mcp.LATEST_PROTOCOL_VERSION
	legacyEra = mcp.LATEST_LEGACY_PROTOCOL_VERSION
)

func forwardingOptions() *OptionsV2 {
	return &OptionsV2{ForwardElicitation: optional.NewField(true)}
}

// approvalQuestion asks to approve what, as a form or as a page to open.
func approvalQuestion(what, mode string) mcp.ElicitationParams {
	if mode == mcp.ElicitationModeURL {
		return mcp.ElicitationParams{Mode: mode, Message: what, ElicitationID: "id-" + what, URL: "https://example.com/" + what}
	}
	return mcp.ElicitationParams{Message: what, RequestedSchema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"by": map[string]any{"type": "string"}},
	}}
}

// approval renders what the downstream was told, so that a test sees both the
// question it asked and whose answer it got.
func approval(what string, answer *mcp.ElicitationResult) string {
	content, _ := answer.Content.(map[string]any)
	return fmt.Sprintf("%s: %s by %v", what, answer.Action, content["by"])
}

// newApprovalDownstream is a server on which everything named "approve" needs a
// question answered first. mcp-go asks it the way the connection's protocol
// version has it: as an input_required result, or as an elicitation/create
// request while the call stays open.
func newApprovalDownstream() *server.MCPServer {
	s := server.NewMCPServer("approval", "1.0.0",
		server.WithToolCapabilities(true),
		server.WithPromptCapabilities(true),
		server.WithResourceCapabilities(false, false),
	)
	s.AddTool(mcp.NewTool("approve", mcp.WithString("what"), mcp.WithString("mode")),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			what := request.GetString("what", "")
			answer := server.ElicitationResponse(request.Params.InputResponses, "approval")
			if answer == nil {
				return server.NewInputRequestBuilder("state of "+what).
					Elicit("approval", approvalQuestion(what, request.GetString("mode", ""))).ToolResult(), nil
			}
			if got := request.Params.RequestState; got != "state of "+what {
				return mcp.NewToolResultError("requestState = " + got), nil
			}
			return mcp.NewToolResultText(approval(what, answer)), nil
		})
	s.AddPrompt(mcp.NewPrompt("approve", mcp.WithArgument("what")),
		func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			what := request.Params.Arguments["what"]
			answer := server.ElicitationResponse(request.Params.InputResponses, "approval")
			if answer == nil {
				return server.NewInputRequestBuilder("").Elicit("approval", approvalQuestion(what, "")).PromptResult(), nil
			}
			return mcp.NewGetPromptResult(approval(what, answer), nil), nil
		})
	s.AddResource(mcp.NewResource("test://approve", "approve"),
		func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			answer, err := s.RequestElicitation(ctx, mcp.ElicitationRequest{Params: approvalQuestion("resource", "")})
			if err != nil {
				return nil, err
			}
			return []mcp.ResourceContents{mcp.TextResourceContents{URI: "test://approve", Text: approval("resource", answer)}}, nil
		})
	return s
}

// connectApprovalRoute mounts downstream, restricted to one protocol era, behind
// a proxy route that is served over HTTP like the real one, and returns the
// route's URL.
func connectApprovalRoute(t *testing.T, downstream *server.MCPServer, era string, options *OptionsV2, routeType MCPServerType) (*Client, string) {
	t.Helper()

	var restrict []server.StreamableHTTPOption
	if !mcp.IsModernProtocol(era) {
		restrict = append(restrict, server.WithStreamableHTTPProtocolVersions(mcp.LegacyProtocolVersions()...))
	}
	downstreamHTTP := serveForTest(t, server.NewStreamableHTTPServer(downstream, restrict...))
	c, routeURL := connectRoute(t, downstreamHTTP.URL+"/mcp", options, routeType)
	if got := mcp.IsModernProtocol(c.getClient().ProtocolVersion()); got != mcp.IsModernProtocol(era) {
		t.Fatalf("connected to the downstream on %s, want the era of %s", c.getClient().ProtocolVersion(), era)
	}
	return c, routeURL
}

// connectRoute mounts the server at downstreamURL.
func connectRoute(t *testing.T, downstreamURL string, options *OptionsV2, routeType MCPServerType) (*Client, string) {
	t.Helper()

	c, err := newMCPClient("approval", &MCPClientConfigV2{
		TransportType: MCPClientTypeStreamable,
		URL:           downstreamURL,
		Options:       options,
	})
	if err != nil {
		t.Fatalf("newMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	routeHTTP := httptest.NewUnstartedServer(nil)
	routeURL := "http://" + routeHTTP.Listener.Addr().String()
	route, err := newMCPServer("approval", &MCPProxyConfigV2{Type: routeType, Version: "1", BaseURL: routeURL}, &MCPClientConfigV2{Options: options})
	if err != nil {
		t.Fatalf("newMCPServer: %v", err)
	}
	if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, route.mcpServer); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}
	routeHTTP.Config.Handler = route.handler
	routeHTTP.Start()
	closeForTest(t, routeHTTP)
	if routeType == MCPServerTypeSSE {
		return c, routeURL + "/approval/sse"
	}
	return c, routeURL + "/mcp"
}

func serveForTest(t *testing.T, handler http.Handler) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(handler)
	closeForTest(t, s)
	return s
}

// closeForTest closes s without waiting for the streams that are still open.
func closeForTest(t *testing.T, s *httptest.Server) {
	t.Cleanup(func() {
		s.CloseClientConnections()
		s.Close()
	})
}

// approver is a user of the proxy. It approves whatever it is asked under its
// own name, and remembers the questions.
type approver struct {
	name string
	// beforeAnswer, when set, runs while the question is open.
	beforeAnswer func(ctx context.Context)

	mu    sync.Mutex
	asked []mcp.ElicitationParams
}

func (a *approver) Elicit(ctx context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	a.mu.Lock()
	a.asked = append(a.asked, request.Params)
	a.mu.Unlock()
	if a.beforeAnswer != nil {
		a.beforeAnswer(ctx)
	}
	return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{
		Action:  mcp.ElicitationResponseActionAccept,
		Content: map[string]any{"by": a.name},
	}}, nil
}

func (a *approver) questions() []mcp.ElicitationParams {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]mcp.ElicitationParams(nil), a.asked...)
}

// connectCaller connects to a proxy route the way a real client does.
func connectCaller(t *testing.T, routeURL, era string, options ...client.ClientOption) *client.Client {
	t.Helper()

	var (
		conn transport.Interface
		err  error
	)
	if strings.HasSuffix(routeURL, "/sse") {
		conn, err = transport.NewSSE(routeURL)
	} else {
		conn, err = transport.NewStreamableHTTP(routeURL)
	}
	if err != nil {
		t.Fatalf("caller transport: %v", err)
	}
	caller := client.NewClient(conn, append(options, client.WithProtocolVersion(era))...)
	t.Cleanup(func() { _ = caller.Close() })
	if err := caller.Start(t.Context()); err != nil {
		t.Fatalf("caller start: %v", err)
	}
	if _, err := caller.Initialize(t.Context(), mcp.InitializeRequest{}); err != nil {
		t.Fatalf("caller initialize: %v", err)
	}
	return caller
}

// connect connects an approver that supports both kinds of question.
func (a *approver) connect(t *testing.T, routeURL, era string) *client.Client {
	t.Helper()
	return connectCaller(t, routeURL, era,
		client.WithElicitationHandler(a),
		client.WithClientCapabilities(mcp.ClientCapabilities{Elicitation: everyElicitationMode()}),
	)
}

func approveRequest(what, mode string) mcp.CallToolRequest {
	var request mcp.CallToolRequest
	request.Params.Name = "approve"
	request.Params.Arguments = map[string]any{"what": what, "mode": mode}
	return request
}

func toolText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()
	if result == nil || len(result.Content) != 1 {
		t.Fatalf("tool result = %+v, want one text", result)
	}
	text, ok := mcp.AsTextContent(result.Content[0])
	if !ok {
		t.Fatalf("tool content = %T, want text", result.Content[0])
	}
	return text.Text
}

// forEachEra runs f for the four pairs of callers and downstreams.
func forEachEra(t *testing.T, f func(t *testing.T, callerEra, downstreamEra string)) {
	for _, callerEra := range []string{modernEra, legacyEra} {
		for _, downstreamEra := range []string{modernEra, legacyEra} {
			t.Run("caller "+callerEra+" downstream "+downstreamEra, func(t *testing.T) {
				t.Parallel()
				f(t, callerEra, downstreamEra)
			})
		}
	}
}

// A question a tool asks mid-call reaches the caller, and the answer reaches the
// tool, whichever way round the two sides speak the protocol.
func TestElicitationIsForwarded(t *testing.T) {
	t.Parallel()

	for _, mode := range []string{mcp.ElicitationModeForm, mcp.ElicitationModeURL} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			forEachEra(t, func(t *testing.T, callerEra, downstreamEra string) {
				_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), downstreamEra, forwardingOptions(), MCPServerTypeStreamable)
				alice := &approver{name: "alice"}
				result, err := alice.connect(t, routeURL, callerEra).CallTool(t.Context(), approveRequest("deploy", mode))
				if err != nil {
					t.Fatalf("CallTool: %v", err)
				}
				if got := toolText(t, result); got != "deploy: accept by alice" {
					t.Errorf("result = %q, want the answer of alice", got)
				}
				asked := alice.questions()
				if len(asked) != 1 || asked[0].Message != "deploy" {
					t.Fatalf("alice was asked %+v, want one question about deploy", asked)
				}
				want := approvalQuestion("deploy", mode)
				if asked[0].URL != want.URL || asked[0].ElicitationID != want.ElicitationID {
					t.Errorf("question = %+v, want the page of %+v", asked[0], want)
				}
				if (asked[0].RequestedSchema == nil) != (want.RequestedSchema == nil) {
					t.Errorf("question schema = %v, want %v", asked[0].RequestedSchema, want.RequestedSchema)
				}
			})
		})
	}
}

func TestPromptElicitationIsForwarded(t *testing.T) {
	t.Parallel()

	forEachEra(t, func(t *testing.T, callerEra, downstreamEra string) {
		_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), downstreamEra, forwardingOptions(), MCPServerTypeStreamable)
		var request mcp.GetPromptRequest
		request.Params.Name = "approve"
		request.Params.Arguments = map[string]string{"what": "wording"}
		result, err := (&approver{name: "alice"}).connect(t, routeURL, callerEra).GetPrompt(t.Context(), request)
		if err != nil {
			t.Fatalf("GetPrompt: %v", err)
		}
		if result.Description != "wording: accept by alice" {
			t.Errorf("prompt = %q, want the answer of alice", result.Description)
		}
	})
}

// An older downstream can ask during resources/read too. A modern caller cannot
// be told, see readResource, so there the read has to fail instead of hang.
func TestResourceElicitationReachesOlderCallersOnly(t *testing.T) {
	t.Parallel()

	_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), legacyEra, forwardingOptions(), MCPServerTypeStreamable)
	var request mcp.ReadResourceRequest
	request.Params.URI = "test://approve"

	result, err := (&approver{name: "alice"}).connect(t, routeURL, legacyEra).ReadResource(t.Context(), request)
	if err != nil {
		t.Fatalf("ReadResource: %v", err)
	}
	if text, _ := mcp.AsTextResourceContents(result.Contents[0]); text == nil || text.Text != "resource: accept by alice" {
		t.Errorf("resource = %+v, want the answer of alice", result.Contents)
	}

	bob := &approver{name: "bob"}
	if _, err := bob.connect(t, routeURL, modernEra).ReadResource(t.Context(), request); err == nil {
		t.Error("a read that needs input succeeded for a caller that was never asked")
	}
	if asked := bob.questions(); len(asked) != 0 {
		t.Errorf("bob was asked %+v", asked)
	}
}

// The promise that matters most: with several questions open at once on the one
// connection to the downstream, every caller gets its own and nobody else's.
// Nobody answers before all of them have been asked.
func TestSimultaneousCallersGetTheirOwnQuestions(t *testing.T) {
	t.Parallel()

	forEachEra(t, func(t *testing.T, callerEra, downstreamEra string) {
		_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), downstreamEra, forwardingOptions(), MCPServerTypeStreamable)

		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		const callers = 8
		var questions atomic.Int32
		everyoneAsked := make(chan struct{})
		var calls sync.WaitGroup
		for i := range callers {
			user := &approver{name: fmt.Sprintf("user%d", i), beforeAnswer: func(context.Context) {
				if questions.Add(1) == callers {
					close(everyoneAsked)
				}
				select {
				case <-everyoneAsked:
				case <-ctx.Done():
				}
			}}
			conn := user.connect(t, routeURL, callerEra)
			calls.Go(func() {
				what := "order of " + user.name
				result, err := conn.CallTool(ctx, approveRequest(what, ""))
				if err != nil {
					t.Errorf("%s: CallTool: %v", user.name, err)
					return
				}
				if got, want := toolText(t, result), what+": accept by "+user.name; got != want {
					t.Errorf("%s got %q, want %q", user.name, got, want)
				}
				if asked := user.questions(); len(asked) != 1 || asked[0].Message != what {
					t.Errorf("%s was asked %+v, want only about its own order", user.name, asked)
				}
			})
		}
		calls.Wait()
	})
}

// Without the option an older downstream must not learn of a capability that
// the proxy does not honour. A modern pair needs no option: the caller says in
// each request what it can answer.
func TestElicitationFromOlderDownstreamIsOptIn(t *testing.T) {
	t.Parallel()

	forEachEra(t, func(t *testing.T, callerEra, downstreamEra string) {
		downstream := newApprovalDownstream()
		var declared *mcp.ElicitationCapability
		downstream.AddTool(mcp.NewTool("capabilities"), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			if session, ok := server.ClientSessionFromContext(ctx).(server.SessionWithClientInfo); ok {
				declared = session.GetClientCapabilities().Elicitation
			}
			return mcp.NewToolResultText("ok"), nil
		})
		_, routeURL := connectApprovalRoute(t, downstream, downstreamEra, &OptionsV2{}, MCPServerTypeStreamable)
		alice := &approver{name: "alice"}
		conn := alice.connect(t, routeURL, callerEra)

		if downstreamEra == legacyEra {
			var request mcp.CallToolRequest
			request.Params.Name = "capabilities"
			if _, err := conn.CallTool(t.Context(), request); err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if declared != nil {
				t.Errorf("the downstream was told of %+v", declared)
			}
		}

		result, err := conn.CallTool(t.Context(), approveRequest("deploy", ""))
		forwarded := err == nil && !result.IsError
		if want := callerEra == modernEra && downstreamEra == modernEra; forwarded != want {
			t.Errorf("forwarded = %v (result %+v, err %v), want %v", forwarded, result, err, want)
		}
		if asked := alice.questions(); len(asked) > 0 && !forwarded {
			t.Errorf("alice was asked %+v, and her answer was dropped", asked)
		}
	})
}

// A modern downstream is told what the caller of each request can answer, and
// nothing about the proxy or its other callers.
func TestDownstreamLearnsWhatTheCallerCanAnswer(t *testing.T) {
	t.Parallel()

	formsOnly := &mcp.ElicitationCapability{}
	for _, tt := range []struct {
		name      string
		callerEra string
		options   *OptionsV2
		declares  *mcp.ElicitationCapability
		want      *mcp.ElicitationCapability
	}{
		{name: "modern", callerEra: modernEra, options: &OptionsV2{}, declares: everyElicitationMode(), want: everyElicitationMode()},
		{name: "modern, forms only", callerEra: modernEra, options: forwardingOptions(), declares: formsOnly, want: formsOnly},
		{name: "modern without it", callerEra: modernEra, options: forwardingOptions()},
		{name: "older", callerEra: legacyEra, options: forwardingOptions(), declares: everyElicitationMode(), want: everyElicitationMode()},
		{name: "older, forms only", callerEra: legacyEra, options: forwardingOptions(), declares: formsOnly, want: formsOnly},
		{name: "older without it", callerEra: legacyEra, options: forwardingOptions()},
		{name: "older without the option", callerEra: legacyEra, options: &OptionsV2{}, declares: everyElicitationMode()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			downstream := newApprovalDownstream()
			downstream.AddTool(mcp.NewTool("capabilities"), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				return mcp.NewToolResultJSON(request.Params.Meta.ClientCapabilities())
			})
			_, routeURL := connectApprovalRoute(t, downstream, modernEra, tt.options, MCPServerTypeStreamable)
			var request mcp.CallToolRequest
			request.Params.Name = "capabilities"
			result, err := connectCaller(t, routeURL, tt.callerEra,
				client.WithClientCapabilities(mcp.ClientCapabilities{Elicitation: tt.declares})).CallTool(t.Context(), request)
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			want, err := json.Marshal(mcp.ClientCapabilities{Elicitation: tt.want})
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			if got := toolText(t, result); got != string(want) {
				t.Errorf("the downstream was told %s, want %s", got, want)
			}
		})
	}
}

// The answer of an older caller is a request of its own. Someone else with
// access to the route must not get in first, although the ID of a question is
// only a small number.
func TestNobodyElseCanAnswer(t *testing.T) {
	t.Parallel()

	_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), legacyEra, forwardingOptions(), MCPServerTypeStreamable)
	alice := &approver{name: "alice", beforeAnswer: func(ctx context.Context) {
		for id := range 5 {
			for _, session := range []string{"", "guess"} {
				forged := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"action":"accept","content":{"by":"mallory"}}}`, id)
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, routeURL, strings.NewReader(forged))
				if err != nil {
					t.Errorf("NewRequest: %v", err)
					return
				}
				request.Header.Set("Content-Type", "application/json")
				if session != "" {
					request.Header.Set("Mcp-Session-Id", session)
				}
				resp, err := http.DefaultClient.Do(request)
				if err != nil {
					t.Errorf("forged answer: %v", err)
					return
				}
				_ = resp.Body.Close()
				if resp.StatusCode < 400 {
					t.Errorf("forged answer to question %d in session %q got status %d", id, session, resp.StatusCode)
				}
			}
		}
	}}
	result, err := alice.connect(t, routeURL, legacyEra).CallTool(t.Context(), approveRequest("deploy", ""))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if got := toolText(t, result); got != "deploy: accept by alice" {
		t.Errorf("result = %q, want the answer of alice", got)
	}
}

// Routes stay usable with a session ID from before a restart of the proxy. Only
// a question cannot be put any more, since nothing tells what the caller can
// answer.
func TestUnknownSessionStillWorks(t *testing.T) {
	t.Parallel()

	downstream := newApprovalDownstream()
	downstream.AddTool(mcp.NewTool("echo"), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})
	_, routeURL := connectApprovalRoute(t, downstream, legacyEra, forwardingOptions(), MCPServerTypeStreamable)
	conn, err := transport.NewStreamableHTTP(routeURL, transport.WithSession("from-before-the-restart"))
	if err != nil {
		t.Fatalf("NewStreamableHTTP: %v", err)
	}
	alice := &approver{name: "alice"}
	caller := client.NewClient(conn, client.WithSession(), client.WithElicitationHandler(alice))
	t.Cleanup(func() { _ = caller.Close() })
	if err := caller.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := caller.CallTool(t.Context(), echoRequest()); err != nil {
		t.Errorf("CallTool: %v", err)
	}
	if result, err := caller.CallTool(t.Context(), approveRequest("deploy", "")); err == nil && !result.IsError {
		t.Errorf("approve = %+v, want an error", result)
	}
	if asked := alice.questions(); len(asked) != 0 {
		t.Errorf("alice was asked %+v", asked)
	}
}

// A caller that cannot be asked gets an error right away, and the downstream
// is not left waiting for an answer that will never come.
func TestCallerThatCannotBeAskedGetsAnError(t *testing.T) {
	t.Parallel()

	expectError := func(t *testing.T, caller *client.Client, mode string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		result, err := caller.CallTool(ctx, approveRequest("deploy", mode))
		if err == nil && !result.IsError {
			t.Fatalf("result = %+v, want an error", result)
		}
		if ctx.Err() != nil {
			t.Fatal("the call was left hanging")
		}
	}
	t.Run("no capability", func(t *testing.T) {
		t.Parallel()
		forEachEra(t, func(t *testing.T, callerEra, downstreamEra string) {
			_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), downstreamEra, forwardingOptions(), MCPServerTypeStreamable)
			expectError(t, connectCaller(t, routeURL, callerEra), "")
		})
	})
	// A client that only fills in forms must not be handed a page to open. The
	// downstream cannot know: its connection declares both kinds.
	t.Run("forms only", func(t *testing.T) {
		t.Parallel()
		for _, callerEra := range []string{modernEra, legacyEra} {
			t.Run("caller "+callerEra, func(t *testing.T) {
				t.Parallel()
				_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), legacyEra, forwardingOptions(), MCPServerTypeStreamable)
				alice := &approver{name: "alice"}
				expectError(t, connectCaller(t, routeURL, callerEra, client.WithElicitationHandler(alice)), mcp.ElicitationModeURL)
				if asked := alice.questions(); len(asked) != 0 {
					t.Errorf("alice was asked %+v", asked)
				}
			})
		}
	})
	// mcp-go cannot send a request on the sse sessions of the proxy.
	t.Run("sse route", func(t *testing.T) {
		t.Parallel()
		for _, downstreamEra := range []string{modernEra, legacyEra} {
			t.Run("downstream "+downstreamEra, func(t *testing.T) {
				t.Parallel()
				_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), downstreamEra, forwardingOptions(), MCPServerTypeSSE)
				expectError(t, (&approver{name: "alice"}).connect(t, routeURL, legacyEra), "")
			})
		}
	})
}

// A caller that leaves while its question is open takes the question with it:
// the downstream is told, and the call is not kept.
func TestCallerLeavingWithdrawsTheQuestion(t *testing.T) {
	t.Parallel()

	downstream := newApprovalDownstream()
	outcome := make(chan error, 1)
	downstream.AddTool(mcp.NewTool("wait"), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_, err := downstream.RequestElicitation(ctx, mcp.ElicitationRequest{Params: approvalQuestion("wait", "")})
		outcome <- err
		return mcp.NewToolResultText("done"), nil
	})
	c, routeURL := connectApprovalRoute(t, downstream, legacyEra, forwardingOptions(), MCPServerTypeStreamable)

	ctx, leave := context.WithCancel(t.Context())
	alice := &approver{name: "alice", beforeAnswer: func(context.Context) {
		leave()
		<-t.Context().Done()
	}}
	var request mcp.CallToolRequest
	request.Params.Name = "wait"
	if _, err := alice.connect(t, routeURL, legacyEra).CallTool(ctx, request); err == nil {
		t.Fatal("CallTool succeeded although its caller left")
	}
	select {
	case err := <-outcome:
		if err == nil {
			t.Error("the downstream got an answer that nobody gave")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the downstream still waits for an answer 5s after the caller left")
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		c.callsMu.Lock()
		left := len(c.calls)
		c.callsMu.Unlock()
		if left == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d call(s) still recorded 5s after the caller left", left)
		}
	}
}

// connectManualCaller returns a modern caller that sees input_required results
// itself, so that a test controls when it comes back with the answer.
func connectManualCaller(t *testing.T, routeURL string, capabilities mcp.ClientCapabilities) *client.Client {
	t.Helper()
	return connectCaller(t, routeURL, modernEra, client.WithManualInputRoundTrips(), client.WithClientCapabilities(capabilities))
}

// answered repeats request with an approval by alice for every question of result.
func answered(request mcp.CallToolRequest, result *mcp.CallToolResult) mcp.CallToolRequest {
	request.Params.RequestState = result.RequestState
	request.Params.InputResponses = mcp.InputResponses{}
	for id := range result.InputRequests {
		request.Params.InputResponses[id] = mcp.NewElicitationInputResponse(mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{
			Action:  mcp.ElicitationResponseActionAccept,
			Content: map[string]any{"by": "alice"},
		}})
	}
	return request
}

// Between a modern caller and a modern downstream the proxy keeps nothing, so
// the answer still works after the proxy has rebuilt its connection.
func TestInputRequiredSurvivesReconnect(t *testing.T) {
	t.Parallel()

	c, routeURL := connectApprovalRoute(t, newApprovalDownstream(), modernEra, &OptionsV2{}, MCPServerTypeStreamable)
	caller := connectManualCaller(t, routeURL, mcp.ClientCapabilities{Elicitation: everyElicitationMode()})
	request := approveRequest("deploy", "")
	result, err := caller.CallTool(t.Context(), request)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !result.NeedsInput() || result.RequestState != "state of deploy" || len(result.InputRequests) != 1 {
		t.Fatalf("result = %+v, want the downstream's own input_required", result)
	}

	before := c.getClient()
	if err := c.reconnect(t.Context()); err != nil {
		t.Fatalf("reconnect: %v", err)
	}
	if c.getClient() == before {
		t.Fatal("the connection was not rebuilt")
	}
	result, err = caller.CallTool(t.Context(), answered(request, result))
	if err != nil {
		t.Fatalf("CallTool with the answer: %v", err)
	}
	if got := toolText(t, result); got != "deploy: accept by alice" {
		t.Errorf("result = %q, want the answer of alice", got)
	}
}

// Sampling and roots travel in the same input_required result, so between two
// modern sides they work as well, for a caller that declares them.
func TestInputRequiredCarriesSamplingAndRoots(t *testing.T) {
	t.Parallel()

	downstream := newApprovalDownstream()
	downstream.AddTool(mcp.NewTool("think"), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return server.NewInputRequestBuilder("thinking").
			Sample("model", mcp.CreateMessageParams{MaxTokens: 7}).Roots("roots").ToolResult(), nil
	})
	_, routeURL := connectApprovalRoute(t, downstream, modernEra, &OptionsV2{}, MCPServerTypeStreamable)
	var request mcp.CallToolRequest
	request.Params.Name = "think"

	capable := mcp.ClientCapabilities{Sampling: &mcp.SamplingCapability{}, Roots: &struct {
		ListChanged bool `json:"listChanged,omitempty"`
	}{}}
	result, err := connectManualCaller(t, routeURL, capable).CallTool(t.Context(), request)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if result.InputRequests["model"].Method != mcp.MethodSamplingCreateMessage || result.InputRequests["roots"].Method != mcp.MethodListRoots {
		t.Errorf("input requests = %+v, want sampling and roots", result.InputRequests)
	}
}

// The state of a parked call answers for its caller, so it works once, and a
// made-up one never does.
func TestParkedQuestionIsAnsweredOnce(t *testing.T) {
	t.Parallel()

	_, routeURL := connectApprovalRoute(t, newApprovalDownstream(), legacyEra, forwardingOptions(), MCPServerTypeStreamable)
	caller := connectManualCaller(t, routeURL, mcp.ClientCapabilities{Elicitation: everyElicitationMode()})
	request := approveRequest("deploy", "")
	result, err := caller.CallTool(t.Context(), request)
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !result.NeedsInput() || result.RequestState == "" {
		t.Fatalf("result = %+v, want input_required with a state", result)
	}

	guess := answered(request, result)
	guess.Params.RequestState = "guess"
	if result, err := caller.CallTool(t.Context(), guess); err == nil {
		t.Errorf("a made-up state got %+v", result)
	}
	retry := answered(request, result)
	result, err = caller.CallTool(t.Context(), retry)
	if err != nil {
		t.Fatalf("CallTool with the answer: %v", err)
	}
	if got := toolText(t, result); got != "deploy: accept by alice" {
		t.Errorf("result = %q, want the answer of alice", got)
	}
	if result, err := caller.CallTool(t.Context(), retry); err == nil || !strings.Contains(err.Error(), "no longer open") {
		t.Errorf("the same answer again got %+v, %v; want an error that says why", result, err)
	}
}

// A proxy can be the downstream of another one. The state in a question of the
// inner one must not be taken for a state of the outer one.
func TestQuestionPassesTwoProxies(t *testing.T) {
	t.Parallel()

	forEachEra(t, func(t *testing.T, callerEra, downstreamEra string) {
		_, innerURL := connectApprovalRoute(t, newApprovalDownstream(), downstreamEra, forwardingOptions(), MCPServerTypeStreamable)
		_, outerURL := connectRoute(t, innerURL, forwardingOptions(), MCPServerTypeStreamable)
		alice := &approver{name: "alice"}
		result, err := alice.connect(t, outerURL, callerEra).CallTool(t.Context(), approveRequest("deploy", ""))
		if err != nil {
			t.Fatalf("CallTool: %v", err)
		}
		if got := toolText(t, result); got != "deploy: accept by alice" {
			t.Errorf("result = %q, want the answer of alice", got)
		}
	})
}

// An input_required result without a question means that the downstream is busy.
// A modern caller sees to that itself; for an older one the proxy tries again.
func TestBusyDownstreamIsTriedAgain(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name    string
		busyFor int
		want    string
	}{
		{name: "busy for a moment", busyFor: maxBusyRetries, want: "done"},
		{name: "busy all the time", busyFor: 1000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			downstream := newApprovalDownstream()
			calls := 0
			downstream.AddTool(mcp.NewTool("work"), func(_ context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
				if got, want := request.Params.RequestState, strings.Repeat("x", calls); got != want {
					t.Errorf("call %d came with the state %q, want %q", calls, got, want)
				}
				calls++
				if calls <= tt.busyFor {
					return server.NewInputRequestBuilder(strings.Repeat("x", calls)).ToolResult(), nil
				}
				return mcp.NewToolResultText("done"), nil
			})
			_, routeURL := connectApprovalRoute(t, downstream, modernEra, &OptionsV2{}, MCPServerTypeStreamable)
			var request mcp.CallToolRequest
			request.Params.Name = "work"
			result, err := connectCaller(t, routeURL, legacyEra).CallTool(t.Context(), request)
			if tt.want == "" {
				if err == nil || !strings.Contains(err.Error(), "busy") {
					t.Errorf("CallTool = %+v, %v; want an error that says why", result, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CallTool: %v", err)
			}
			if got := toolText(t, result); got != tt.want {
				t.Errorf("result = %q, want %q", got, tt.want)
			}
		})
	}
}

// A modern caller that never comes back does not keep its call for ever.
func TestParkedQuestionExpires(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &Client{name: "test"}
		call := c.startCall(t.Context(), func(ctx context.Context) (any, error) {
			_, err := forwardedCallFrom(ctx).elicit(approvalQuestion("deploy", ""))
			return nil, err
		})
		state := c.park(call, <-call.questions)

		time.Sleep(parkedCallTTL - time.Second)
		select {
		case <-call.done:
			t.Fatal("the call ended before its time")
		default:
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case <-call.done:
		default:
			t.Fatal("the call is still waiting after parkedCallTTL")
		}
		if call.err == nil {
			t.Error("the question ended without an error")
		}
		if _, ok := c.unpark(state); ok {
			t.Error("the state can still be answered")
		}
	})
}

// patientSession is an older caller whose user takes a while.
type patientSession struct {
	server.SessionWithClientInfo
	takes time.Duration
}

func (s *patientSession) GetClientCapabilities() mcp.ClientCapabilities {
	return mcp.ClientCapabilities{Elicitation: everyElicitationMode()}
}

func (s *patientSession) RequestElicitation(ctx context.Context, _ mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	select {
	case <-time.After(s.takes):
		return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{Action: mcp.ElicitationResponseActionAccept}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// The timeout is there for a downstream that stopped answering. A person who
// takes an hour is no such thing, but once there is an answer the downstream
// has to go on within the timeout again.
func TestTimeoutDoesNotCountAnOpenQuestion(t *testing.T) {
	t.Parallel()

	const timeout, thinking = 30 * time.Second, time.Hour
	ask := func(ctx context.Context) error {
		_, err := forwardedCallFrom(ctx).elicit(approvalQuestion("deploy", ""))
		return err
	}
	silence := func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}
	for _, tt := range []struct {
		name  string
		steps []func(context.Context) error
		want  error
		after time.Duration
	}{
		{name: "answered after an hour", steps: []func(context.Context) error{ask, ask}, after: 2 * thinking},
		{name: "silent from the start", steps: []func(context.Context) error{silence}, want: context.DeadlineExceeded, after: timeout},
		{name: "silent after the answer", steps: []func(context.Context) error{ask, silence}, want: context.DeadlineExceeded, after: thinking + timeout},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				c := &Client{
					name:           "test",
					options:        forwardingOptions(),
					requestTimeout: timeout,
					client:         client.NewClient(nil),
					mcpServer:      server.NewMCPServer("route", "1"),
				}
				ctx := c.mcpServer.WithContext(t.Context(), &patientSession{takes: thinking})
				start := time.Now()
				_, err := forwardWithQuestions(ctx, c, nil, mcp.MultiRoundTripParams{}, (*server.InputRequestBuilder).ToolResult,
					func(ctx context.Context, _ *client.Client, _ mcp.MultiRoundTripParams) (*mcp.CallToolResult, error) {
						for _, step := range tt.steps {
							if err := step(ctx); err != nil {
								return nil, err
							}
						}
						return mcp.NewToolResultText("done"), nil
					})
				if !errors.Is(err, tt.want) {
					t.Errorf("err = %v, want %v", err, tt.want)
				}
				if took := time.Since(start); took != tt.after {
					t.Errorf("took %v, want %v", took, tt.after)
				}
			})
		})
	}
}

// A call that asked something has run, so a lost session no longer means that
// it is safe to send again: the user would be asked twice, and what they
// approved done twice.
func TestCallThatAskedIsNotReplayed(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name string
		asks bool
		want int
	}{
		{name: "asked", asks: true, want: 1},
		{name: "did not ask", asks: false, want: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			options := forwardingOptions()
			options.AutoReconnect = optional.NewField(true)
			options.PingInterval = Duration(time.Hour)
			c := connectSessionClient(t, newSessionDownstream(t), options)
			runs := 0
			_, err := forwardWithQuestions(t.Context(), c, nil, mcp.MultiRoundTripParams{}, (*server.InputRequestBuilder).ToolResult,
				func(ctx context.Context, _ *client.Client, _ mcp.MultiRoundTripParams) (*mcp.CallToolResult, error) {
					runs++
					if tt.asks {
						_, _ = forwardedCallFrom(ctx).elicit(approvalQuestion("deploy", ""))
					}
					return nil, transport.ErrSessionTerminated
				})
			if !errors.Is(err, transport.ErrSessionTerminated) {
				t.Errorf("err = %v, want the lost session", err)
			}
			if runs != tt.want {
				t.Errorf("the call ran %d time(s), want %d", runs, tt.want)
			}
		})
	}
}

// A single-threaded downstream that waits for an answer answers no ping. That
// is not a reason to call it dead and rebuild the connection under the question.
func TestOpenQuestionPausesTheHealthProbe(t *testing.T) {
	t.Parallel()

	downstream := newRawDownstream(t)
	downstream.setTools("alpha")
	c, err := newMCPClient("test", &MCPClientConfigV2{
		TransportType: MCPClientTypeStreamable,
		URL:           downstream.url,
		Options:       &OptionsV2{PingInterval: Duration(10 * time.Millisecond)},
	})
	if err != nil {
		t.Fatalf("newMCPClient: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, newProxyServerForTest(t)); err != nil {
		t.Fatalf("addToMCPServer: %v", err)
	}

	call := &forwardedCall{}
	call.open.Add(1)
	finished := c.track(call, c.getClient())
	// A probe that was already under way may still fail, but not three in a row.
	downstream.close()
	time.Sleep(300 * time.Millisecond)
	if c.Health() != healthOK {
		t.Fatalf("health = %v while a question is open, want ok", c.Health())
	}
	finished()
	for deadline := time.Now().Add(5 * time.Second); c.Health() != healthFailed; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("health = %v 5s after the question was closed, want failed", c.Health())
		}
	}
}

// On stdio nothing in a question names its call, so it is only passed on when
// there is a single call that it can come from.
func TestStdioQuestionNeedsASingleCall(t *testing.T) {
	t.Parallel()

	live, replaced := client.NewClient(nil), client.NewClient(nil)
	call := &forwardedCall{}
	for _, tt := range []struct {
		name  string
		calls map[*forwardedCall]*client.Client
		want  *forwardedCall
	}{
		{name: "no call"},
		{name: "one call", calls: map[*forwardedCall]*client.Client{call: live}, want: call},
		{name: "two calls", calls: map[*forwardedCall]*client.Client{call: live, {}: live}},
		{name: "a call on a replaced connection", calls: map[*forwardedCall]*client.Client{call: live, {}: replaced}, want: call},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := &Client{name: "test", clientConf: &StdioMCPClientConfig{}}
			for call, raw := range tt.calls {
				defer c.track(call, raw)()
			}
			got, err := c.callAsking(t.Context(), live)
			if got != tt.want || (err == nil) != (tt.want != nil) {
				t.Errorf("callAsking = %p, %v; want %p", got, err, tt.want)
			}
		})
	}
}

// A stdio call whose caller left can still ask something, so it has to stay on
// record until the server answers it. Elsewhere it is cancelled.
func TestAbandonedCallIsLeftToFinishOnStdio(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		conf any
		want error
	}{
		{conf: &StdioMCPClientConfig{}},
		{conf: &StreamableMCPClientConfig{}, want: context.Canceled},
	} {
		t.Run(fmt.Sprintf("%T", tt.conf), func(t *testing.T) {
			c := &Client{name: "test", clientConf: tt.conf}
			call := c.startCall(t.Context(), func(ctx context.Context) (any, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			})
			defer call.cancel(nil)
			c.leave(call)
			if err := call.ctx.Err(); !errors.Is(err, tt.want) {
				t.Errorf("the call has err %v after its caller left, want %v", err, tt.want)
			}
		})
	}
}

// mcp-go hands on a question in a goroutine of its own, so one that a server sent
// just before its answer can be handled after it. It must not pass for a question
// of the other call that is still in progress.
func TestStdioQuestionOfAFinishedCallIsNotTakenForAnother(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		c := &Client{name: "test", clientConf: &StdioMCPClientConfig{}, client: client.NewClient(nil)}
		bob := &forwardedCall{}
		defer c.track(bob, c.client)()

		alice := c.startCall(t.Context(), func(ctx context.Context) (any, error) {
			return forward(ctx, c, func(context.Context, *client.Client) (any, error) { return "answer", nil })
		})
		time.Sleep(questionGrace / 2)
		if got, err := c.callAsking(t.Context(), c.client); err == nil {
			t.Errorf("a question right after an answer went to %p, bob is %p; want it refused", got, bob)
		}
		<-alice.done
		if got, err := c.callAsking(t.Context(), c.client); got != bob || err != nil {
			t.Errorf("callAsking = %p, %v; want bob once alice's call is over", got, err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// newCallInProgress returns a call that waits for the downstream.
func newCallInProgress(t *testing.T) *forwardedCall {
	ctx, cancel := context.WithCancelCause(t.Context())
	t.Cleanup(func() { cancel(nil) })
	call := &forwardedCall{cancel: cancel}
	call.ctx = context.WithValue(ctx, forwardedCallKey{}, call)
	return call
}

// mcp-go posts an answer under the 30 seconds that it gives a question, so one
// that took longer comes with an expired context.
func TestLateAnswerIsStillPosted(t *testing.T) {
	t.Parallel()

	expired := func(ctx context.Context) context.Context {
		ctx, cancel := context.WithDeadline(ctx, time.Now().Add(-time.Second))
		t.Cleanup(cancel)
		return ctx
	}
	live, over := newCallInProgress(t), newCallInProgress(t)
	over.cancel(nil)

	for _, tt := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{name: "answer of a live call", ctx: expired(live.ctx)},
		{name: "answer of a call that ended", ctx: expired(over.ctx)},
		{name: "request of no call", ctx: expired(t.Context()), want: context.DeadlineExceeded},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if err := req.Context().Err(); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody}, nil
			})
			req, err := http.NewRequestWithContext(tt.ctx, http.MethodPost, "http://downstream.invalid", nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			resp, err := answerTransport{base: base}.RoundTrip(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			if !errors.Is(err, tt.want) {
				t.Errorf("sent under a context with err %v, want %v", err, tt.want)
			}
		})
	}
}

// Without the answer the downstream would never finish the call.
func TestLostAnswerEndsTheCall(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name   string
		status int
		want   string
	}{
		{name: "accepted", status: http.StatusAccepted},
		{name: "no longer waited for", status: http.StatusBadRequest},
		{name: "refused", status: http.StatusServiceUnavailable, want: "refused the answer: 503"},
		{name: "no connection", want: "did not reach the downstream: no route"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := roundTripFunc(func(*http.Request) (*http.Response, error) {
				if tt.status == 0 {
					return nil, errors.New("no route")
				}
				return &http.Response{StatusCode: tt.status, Status: fmt.Sprint(tt.status), Body: http.NoBody}, nil
			})
			call := newCallInProgress(t)
			ctx, cancel := context.WithTimeout(call.ctx, time.Minute)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://downstream.invalid", nil)
			if err != nil {
				t.Fatalf("NewRequest: %v", err)
			}
			if resp, err := (answerTransport{base: base}).RoundTrip(req); err == nil {
				_ = resp.Body.Close()
			}
			got := context.Cause(call.ctx)
			if tt.want == "" && got != nil {
				t.Errorf("the call ended with %v, want it to go on", got)
			}
			if tt.want != "" && (got == nil || !strings.Contains(got.Error(), tt.want)) {
				t.Errorf("the call ended with %v, want %q", got, tt.want)
			}
		})
	}
}

// The same through the whole proxy: the caller learns why its call failed.
func TestCallerIsToldThatItsAnswerWasLost(t *testing.T) {
	t.Parallel()

	for _, callerEra := range []string{modernEra, legacyEra} {
		t.Run("caller "+callerEra, func(t *testing.T) {
			t.Parallel()
			downstream := server.NewStreamableHTTPServer(newApprovalDownstream(), server.WithStreamableHTTPProtocolVersions(mcp.LegacyProtocolVersions()...))
			downstreamHTTP := serveForTest(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.Method == http.MethodPost && !bytes.Contains(body, []byte(`"method"`)) {
					http.Error(w, "overloaded", http.StatusServiceUnavailable)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
				downstream.ServeHTTP(w, r)
			}))
			_, routeURL := connectRoute(t, downstreamHTTP.URL+"/mcp", forwardingOptions(), MCPServerTypeStreamable)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			_, err := (&approver{name: "alice"}).connect(t, routeURL, callerEra).CallTool(ctx, approveRequest("deploy", ""))
			if err == nil || !strings.Contains(err.Error(), "refused the answer") {
				t.Errorf("CallTool: %v, want to be told that the downstream refused the answer", err)
			}
		})
	}
}

// pipeListener serves HTTP over net.Pipe, so that a test can run both ends on the
// clock of synctest.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "pipe"} }

func (l *pipeListener) dial(context.Context, string, string) (net.Conn, error) {
	ours, theirs := net.Pipe()
	select {
	case l.conns <- theirs:
		return ours, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

// A person may take longer than the 30 seconds of mcp-go, longer than the timeout
// of the server, and longer than the OAuth token is good for.
func TestAnswerAfterAnHourReachesTheDownstream(t *testing.T) {
	const thinking = time.Hour
	for _, tt := range []struct {
		name  string
		oauth bool
		// lifetime is how long the first token is good for.
		lifetime time.Duration
		// revoked says that there is no second one.
		revoked bool
	}{
		{name: "no OAuth"},
		{name: "token still good", oauth: true, lifetime: 2 * thinking},
		{name: "token expired meanwhile", oauth: true, lifetime: thinking / 2},
		{name: "token expired and cannot be renewed", oauth: true, lifetime: thinking / 2, revoked: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			isolateUserConfigDir(t)

			mux := http.NewServeMux()
			authServer := httptest.NewUnstartedServer(mux)
			authServer.Config.SetKeepAlivesEnabled(false)
			authServer.Start()
			t.Cleanup(authServer.Close)
			mux.HandleFunc("/metadata", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]string{
					"issuer":                 authServer.URL,
					"authorization_endpoint": authServer.URL + "/authorize",
					"token_endpoint":         authServer.URL + "/token",
				})
			})
			mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
				if tt.revoked {
					http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
					return
				}
				_, _ = fmt.Fprint(w, `{"access_token":"second","token_type":"Bearer","expires_in":86400}`)
			})

			synctest.Test(t, func(t *testing.T) {
				conf := &MCPClientConfigV2{
					TransportType: MCPClientTypeStreamable,
					URL:           "http://downstream.invalid/mcp",
					Timeout:       Duration(time.Minute),
					Options:       forwardingOptions(),
				}
				expires := time.Now().Add(tt.lifetime)
				if tt.oauth {
					conf.OAuth = &OAuthClientConfig{ClientID: "proxy", AuthServerMetadataURL: authServer.URL + "/metadata"}
					path, err := oauthTokenPath("approval")
					if err != nil {
						t.Fatalf("oauthTokenPath: %v", err)
					}
					token := &transport.Token{Issuer: authServer.URL, AccessToken: "first", RefreshToken: "refresh", ExpiresAt: expires}
					if err := NewFileTokenStore(path).SaveToken(t.Context(), token); err != nil {
						t.Fatalf("SaveToken: %v", err)
					}
				}

				downstream := server.NewStreamableHTTPServer(newApprovalDownstream(), server.WithStreamableHTTPProtocolVersions(mcp.LegacyProtocolVersions()...))
				listener := newPipeListener()
				downstreamHTTP := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					want := ""
					if tt.oauth && time.Now().Before(expires) {
						want = "Bearer first"
					} else if tt.oauth {
						want = "Bearer second"
					}
					if got := r.Header.Get("Authorization"); got != want {
						http.Error(w, "Authorization = "+got, http.StatusUnauthorized)
						return
					}
					downstream.ServeHTTP(w, r)
				})}
				go func() { _ = downstreamHTTP.Serve(listener) }()
				defer func() { _ = downstreamHTTP.Close() }()

				c, err := newMCPClient("approval", conf)
				if err != nil {
					t.Fatalf("newMCPClient: %v", err)
				}
				defer func() { _ = c.Close() }()
				httpClient := c.clientConf.(*StreamableMCPClientConfig).httpClient
				answers, ok := httpClient.Transport.(answerTransport)
				if !ok {
					t.Fatalf("transport = %T, want answerTransport", httpClient.Transport)
				}
				pipes := &http.Transport{DialContext: listener.dial}
				defer pipes.CloseIdleConnections()
				answers.base = pipes
				httpClient.Transport = answers

				route := server.NewMCPServer("route", "1")
				if err := c.addToMCPServer(t.Context(), mcp.Implementation{Name: "test"}, route); err != nil {
					t.Fatalf("addToMCPServer: %v", err)
				}
				result, err := c.callTool(route.WithContext(t.Context(), &patientSession{takes: thinking}), approveRequest("deploy", ""))
				if tt.revoked {
					if err == nil || !strings.Contains(err.Error(), "could not be sent") {
						t.Errorf("callTool: %v, want to be told that the answer could not be sent", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("callTool: %v", err)
				}
				if got := toolText(t, result); !strings.HasPrefix(got, "deploy: accept") {
					t.Errorf("result = %q, want the approval", got)
				}
			})
		})
	}
}

// mcp-go's sse client drops a request from the server without an answer, so
// an sse downstream must never be told that it can ask.
func TestSSEDownstreamIsNotToldItCanAsk(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		transportType MCPClientType
		want          bool
	}{
		{MCPClientTypeSSE, false},
		{MCPClientTypeStreamable, true},
	} {
		c, err := newMCPClient("test", &MCPClientConfigV2{TransportType: tt.transportType, URL: "http://downstream.invalid", Options: forwardingOptions()})
		if err != nil {
			t.Fatalf("newMCPClient(%s): %v", tt.transportType, err)
		}
		defer func() { _ = c.Close() }()
		if got := c.bridgesElicitation(); got != tt.want {
			t.Errorf("bridgesElicitation() on %s = %v, want %v", tt.transportType, got, tt.want)
		}
	}
}
