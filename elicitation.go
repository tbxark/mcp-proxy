package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// A downstream can need something from the user in the middle of a call: a
// confirmation, a missing value, a sign-in in the browser. The two protocol
// eras ask in opposite ways, and the proxy sits between any mix of them:
//
//   - A modern server (2026-07-28) ends the call with an input_required result
//     and the caller repeats it with the answers. Everything travels in that one
//     call, so the proxy passes both through untouched and keeps no state. Each
//     forwarded request declares what its own caller can answer.
//   - An older server sends elicitation/create back over the connection and
//     keeps the call open meanwhile. That connection is shared by every caller,
//     and its capabilities were declared once, for all of them. So this half is
//     opt-in (options.forwardElicitation), and a question is only passed on when
//     it is certain which caller it belongs to; see callAsking.
//
// The caller's era decides how it is asked in turn. A modern one gets the
// input_required result, and a call to an older server is parked until it comes
// back. An older one gets elicitation/create on its own response stream; for a
// modern server mcp-go does that by itself. An older caller can only answer with
// a session ID, so it needs the option in either case; see callerSessionIDs.

// callerCapabilities returns what the caller of the request being handled can
// be asked for. A modern caller says so in the request, and an older one said so
// on initialize, which only a route with options.forwardElicitation remembers;
// see callerSessionIDs. Anything else a caller declares concerns features the
// proxy does not forward, so it is left out.
func (c *Client) callerCapabilities(ctx context.Context, meta *mcp.Meta) mcp.ClientCapabilities {
	if server.IsModernRequest(ctx) {
		declared := meta.ClientCapabilities()
		if declared == nil {
			return mcp.ClientCapabilities{}
		}
		return mcp.ClientCapabilities{
			Elicitation: declared.Elicitation,
			Sampling:    declared.Sampling,
			Roots:       declared.Roots,
		}
	}
	// The sse sessions of mcp-go cannot carry a question, so they fail the
	// first half of this.
	session, ok := server.ClientSessionFromContext(ctx).(interface {
		server.SessionWithElicitation
		server.SessionWithClientInfo
	})
	if !ok || !c.options.forwardElicitation() {
		return mcp.ClientCapabilities{}
	}
	return mcp.ClientCapabilities{Elicitation: session.GetClientCapabilities().Elicitation}
}

// callerSessionIDs gives every older caller of a route a session ID. Routes are
// stateless otherwise, but the answer to elicitation/create arrives as a request
// of its own, and the session ID is what leads it back to the call that asked.
// It is random, so nobody else can answer for the caller. Any ID is accepted, as
// before: a caller that connected before the proxy restarted keeps working, it
// just cannot be asked anything until it connects again.
type callerSessionIDs struct {
	server.StatelessSessionIdManager
}

func (*callerSessionIDs) Generate() string { return rand.Text() }

// callerSessionTTL is how long the capabilities of an idle caller are kept. A
// question that is still open by then is given up. A caller that connects anew for
// every call and never ends its session leaves about 10 KB behind each time.
const callerSessionTTL = 8 * time.Hour

func everyElicitationMode() *mcp.ElicitationCapability {
	return &mcp.ElicitationCapability{Form: &struct{}{}, URL: &struct{}{}}
}

// canAnswer reports whether capability covers a question of the given mode. No
// mode at all means form, on both sides.
func canAnswer(capability *mcp.ElicitationCapability, mode string) bool {
	if capability == nil {
		return false
	}
	if mode == mcp.ElicitationModeURL {
		return capability.URL != nil
	}
	return capability.Form != nil || capability.URL == nil
}

// bridgesElicitation reports whether questions from an older downstream are
// passed on. mcp-go's sse client drops requests from the server without an
// answer, so the capability must not be declared there: the downstream would
// wait forever.
func (c *Client) bridgesElicitation() bool {
	_, sse := c.clientConf.(*SSEMCPClientConfig)
	return c.options.forwardElicitation() && !sse
}

// forwardedCall is one caller's request while an older downstream works on it.
// It runs in its own goroutine, because it can outlive the request that started
// it: a modern caller is asked by answering that request.
type forwardedCall struct {
	// ctx covers the work on the downstream, and ends with it. The cause given
	// to cancel is what the caller is told.
	ctx    context.Context
	cancel context.CancelCauseFunc

	questions chan *question
	// left is closed once nobody waits for the call any more.
	left     chan struct{}
	leftOnce sync.Once

	// done is closed after result and err are set.
	done   chan struct{}
	result any
	err    error

	// asked is set by the first question, and never cleared.
	asked atomic.Bool

	// open counts the questions that wait for an answer.
	open atomic.Int32

	// raw is the transport the call was sent on, guarded by Client.callsMu.
	raw *client.Client
}

type question struct {
	params mcp.ElicitationParams
	answer chan elicitationAnswer
}

type elicitationAnswer struct {
	result *mcp.ElicitationResult
	err    error
}

type forwardedCallKey struct{}

// forwardedCallFrom returns the call that ctx belongs to, or nil.
func forwardedCallFrom(ctx context.Context) *forwardedCall {
	call, _ := ctx.Value(forwardedCallKey{}).(*forwardedCall)
	return call
}

// elicit puts a question of the downstream to whoever waits for the call. It is
// bound to the call and not to a context of the transport: mcp-go gives a
// request from a streamable-http server 30 seconds, and a person may need more.
func (call *forwardedCall) elicit(params mcp.ElicitationParams) (*mcp.ElicitationResult, error) {
	call.asked.Store(true)
	call.open.Add(1)
	defer call.open.Add(-1)

	q := &question{params: params, answer: make(chan elicitationAnswer, 1)}
	select {
	case call.questions <- q:
	case <-call.left:
		return nil, errors.New("the caller has gone")
	case <-call.ctx.Done():
		return nil, call.ctx.Err()
	}
	select {
	case answer := <-q.answer:
		return answer.result, answer.err
	case <-call.left:
		return nil, errors.New("the caller has gone")
	case <-call.ctx.Done():
		return nil, call.ctx.Err()
	}
}

// startCall runs do for a caller that may leave before it is finished.
func (c *Client) startCall(ctx context.Context, do func(context.Context) (any, error)) *forwardedCall {
	ctx, end := c.withLifetime(context.WithoutCancel(ctx))
	ctx, cancel := context.WithCancelCause(ctx)
	call := &forwardedCall{
		cancel:    cancel,
		questions: make(chan *question),
		left:      make(chan struct{}),
		done:      make(chan struct{}),
	}
	call.ctx = context.WithValue(ctx, forwardedCallKey{}, call)
	go func() {
		defer end()
		defer close(call.done)
		// The server's own recovery only covers the goroutine of a handler.
		defer func() {
			if r := recover(); r != nil {
				call.err = fmt.Errorf("panic while forwarding: %v", r)
			}
		}()
		call.result, call.err = do(call.ctx)
		if call.err != nil && call.ctx.Err() != nil {
			call.err = redactURLCredentials(context.Cause(call.ctx))
		}
	}()
	return call
}

// leave gives up on a call that nobody waits for any more. It is cancelled,
// except on stdio, where it is left to finish: a server need not answer a
// cancelled request, and without that answer callAsking could never again be
// certain that a later question is not from this call.
func (c *Client) leave(call *forwardedCall) {
	call.leftOnce.Do(func() { close(call.left) })
	if _, stdio := c.clientConf.(*StdioMCPClientConfig); !stdio {
		call.cancel(nil)
	}
}

// track records that call is in progress on raw until the returned func is
// called.
func (c *Client) track(call *forwardedCall, raw *client.Client) func() {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	if c.calls == nil {
		c.calls = map[*forwardedCall]struct{}{}
	}
	call.raw = raw
	c.calls[call] = struct{}{}
	return func() {
		c.callsMu.Lock()
		defer c.callsMu.Unlock()
		delete(c.calls, call)
	}
}

// questionGrace is how much longer a finished call counts as in progress on
// stdio. It guards against a server that asks and then answers the call without
// waiting: mcp-go hands on every question in a goroutine of its own, so that one
// can be handled after the answer, and would then be taken for one of another
// call. Nothing tells when the goroutine has run, so this is a margin and no
// guarantee. A server that waits for its question does not depend on it.
const questionGrace = 5 * time.Millisecond

// callAsking returns the call that a question received on raw belongs to, or an
// error when that is not certain. Asking the wrong caller would let one user
// approve what another one started, so a doubtful question is refused.
//
// Over streamable-http the question arrives on the response stream of its call,
// and mcp-go hands on the context of that call. Over stdio every message shares
// one pipe and nothing in the question names the call, so it can only be placed
// while a single call is in progress.
func (c *Client) callAsking(ctx context.Context, raw *client.Client) (*forwardedCall, error) {
	if call := forwardedCallFrom(ctx); call != nil {
		return call, nil
	}
	if _, stdio := c.clientConf.(*StdioMCPClientConfig); !stdio {
		return nil, errors.New("the question does not belong to a call")
	}
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	var asking *forwardedCall
	for call := range c.calls {
		if call.raw != raw {
			continue
		}
		if asking != nil {
			return nil, errors.New("several calls are in progress on this stdio server, so it is not certain whose question this is")
		}
		asking = call
	}
	if asking == nil {
		return nil, errors.New("no call is in progress that the question could belong to")
	}
	return asking, nil
}

// awaitsAnswer reports whether a question received on raw is still open.
func (c *Client) awaitsAnswer(raw *client.Client) bool {
	c.callsMu.Lock()
	defer c.callsMu.Unlock()
	for call := range c.calls {
		if call.raw == raw && call.open.Load() > 0 {
			return true
		}
	}
	return false
}

// elicitationHandler receives the questions that arrive on one transport.
type elicitationHandler struct {
	client *Client
	raw    *client.Client
}

func (h *elicitationHandler) Elicit(ctx context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	call, err := h.client.callAsking(ctx, h.raw)
	if err != nil {
		slog.Warn("Refused a question from the downstream", "client", h.client.name, "err", err)
		return nil, err
	}
	result, err := call.elicit(request.Params)
	// The answer is posted under a context that may have expired by now. Only a
	// token that is still good is accepted then, so renew it here if necessary.
	if remote, ok := h.raw.GetTransport().(*transport.StreamableHTTP); ok && remote.GetOAuthHandler() != nil {
		if _, err := remote.GetOAuthHandler().GetAuthorizationHeader(call.ctx); err != nil {
			call.cancel(fmt.Errorf("the answer could not be sent to the downstream: %w", oauthAwareError(h.client.name, err)))
		}
	}
	return result, err
}

// parkedCallTTL is how long a call waits for a modern caller to come back with
// the answer. One that never does cannot be told from one that takes its time.
const parkedCallTTL = 10 * time.Minute

// parkedQuestionID is the key of the one question asked per round trip.
const parkedQuestionID = "elicitation"

type parkedCall struct {
	call     *forwardedCall
	question *question
	expiry   *time.Timer
}

// park keeps call until the caller repeats its request with the returned state.
// The state is random because it is all that names the call: whoever holds it
// answers for the caller that was asked.
func (c *Client) park(call *forwardedCall, q *question) string {
	state := rand.Text()
	c.parkedMu.Lock()
	defer c.parkedMu.Unlock()
	if c.parked == nil {
		c.parked = map[string]parkedCall{}
	}
	c.parked[state] = parkedCall{call: call, question: q, expiry: time.AfterFunc(parkedCallTTL, func() {
		if _, ok := c.unpark(state); ok {
			slog.Warn("Gave up on a question that was never answered", "client", c.name)
			c.leave(call)
		}
	})}
	return state
}

// unpark takes a parked call out, so that a state works once.
func (c *Client) unpark(state string) (parkedCall, bool) {
	c.parkedMu.Lock()
	defer c.parkedMu.Unlock()
	parked, ok := c.parked[state]
	if ok {
		parked.expiry.Stop()
		delete(c.parked, state)
	}
	return parked, ok
}

// forwardWithQuestions is forward for a request during which the downstream may
// ask the user something. The answers come from the caller of that request, and
// from nobody else. inputRequired renders a question as the result a modern
// caller expects; it is nil for a method whose handlers cannot return one, and
// then a modern caller is never asked.
func forwardWithQuestions[T interface{ NeedsInput() bool }](
	ctx context.Context,
	c *Client,
	meta *mcp.Meta,
	roundTrip mcp.MultiRoundTripParams,
	inputRequired func(*server.InputRequestBuilder) T,
	do func(context.Context, *client.Client, mcp.MultiRoundTripParams) (T, error),
) (T, error) {
	var zero T
	modern := server.IsModernRequest(ctx)
	capabilities := c.callerCapabilities(ctx, meta)
	if inputRequired != nil {
		ctx = client.WithRequestClientCapabilities(ctx, capabilities)
	} else {
		ctx = client.WithRequestClientCapabilities(ctx, mcp.ClientCapabilities{})
	}

	var call *forwardedCall
	if parked, ok := c.unpark(roundTrip.RequestState); ok {
		answer := elicitationAnswer{result: server.ElicitationResponse(roundTrip.InputResponses, parkedQuestionID)}
		if answer.result == nil {
			answer.err = errors.New("the caller came back without an answer")
		}
		parked.question.answer <- answer
		call = parked.call
	} else if !c.asksWhileCalled() {
		return forwardInputRequired(ctx, c, roundTrip, inputRequired != nil && modern, inputRequired != nil && capabilities.Elicitation != nil, do)
	} else if roundTrip.RequestState != "" {
		return zero, errors.New("this question is no longer open: it was already answered, expired, or was asked before the proxy restarted; make the call again")
	} else {
		call = c.startCall(ctx, func(ctx context.Context) (any, error) {
			return forward(ctx, c, func(ctx context.Context, cl *client.Client) (T, error) { return do(ctx, cl, roundTrip) })
		})
	}

	for {
		// The timeout bounds the silence of the downstream, not the call: it
		// starts afresh after a question, and the time that one was open does
		// not count.
		var silent <-chan time.Time
		if c.requestTimeout > 0 {
			silent = time.After(c.requestTimeout)
		}
		select {
		case <-call.done:
			result, ok := call.result.(T)
			if !ok && call.err == nil {
				return zero, errors.New("requestState belongs to a different kind of request")
			}
			return result, call.err
		case <-ctx.Done():
			c.leave(call)
			return zero, ctx.Err()
		case <-silent:
			c.leave(call)
			return zero, fmt.Errorf("the downstream did not answer within %s: %w", c.requestTimeout, context.DeadlineExceeded)
		case q := <-call.questions:
			if !canAnswer(capabilities.Elicitation, q.params.Mode) || modern && inputRequired == nil {
				q.answer <- elicitationAnswer{err: errors.New("the caller cannot be asked this kind of question")}
				continue
			}
			if !modern {
				q.answer <- c.askOlderCaller(ctx, call, q.params)
				continue
			}
			builder := server.NewInputRequestBuilder(c.park(call, q))
			return inputRequired(builder.Elicit(parkedQuestionID, q.params)), nil
		}
	}
}

// asksWhileCalled reports whether the downstream asks its questions while a call
// is open, so that the proxy has to keep the call.
func (c *Client) asksWhileCalled() bool {
	cl := c.getClient()
	return c.bridgesElicitation() && cl != nil && !mcp.IsModernProtocol(cl.ProtocolVersion())
}

// maxBusyRetries is how often a request is repeated for a downstream that is
// busy. mcp-go's client does the same when it handles input_required itself.
const maxBusyRetries = 2

// forwardInputRequired is forward for a downstream that ends a call with an
// input_required result when it needs something. returnable says that the caller
// understands that result, and askable that mcp-go can put the questions in it to
// the caller, which is then an older one.
func forwardInputRequired[T interface{ NeedsInput() bool }](
	ctx context.Context,
	c *Client,
	roundTrip mcp.MultiRoundTripParams,
	returnable, askable bool,
	do func(context.Context, *client.Client, mcp.MultiRoundTripParams) (T, error),
) (T, error) {
	var zero T
	for retries := 0; ; retries++ {
		result, err := forward(ctx, c, func(ctx context.Context, cl *client.Client) (T, error) { return do(ctx, cl, roundTrip) })
		if err != nil || !result.NeedsInput() || returnable {
			return result, err
		}
		requested := requestedInput(result)
		if len(requested.InputRequests) > 0 {
			// A downstream that respects the declared capabilities does not get
			// here with a caller that cannot be asked, but mcp-go does not check.
			if !askable {
				return zero, errors.New("the downstream needs input from the user, and this caller cannot be asked for it")
			}
			return result, nil
		}
		// Without a question the result means: busy, try again.
		if retries == maxBusyRetries {
			return zero, errors.New("the downstream is busy; try again later")
		}
		roundTrip.RequestState = requested.RequestState
	}
}

// requestedInput returns what an input_required result asks for.
func requestedInput(result any) mcp.MultiRoundTripResult {
	switch result := result.(type) {
	case *mcp.CallToolResult:
		return result.MultiRoundTripResult
	case *mcp.GetPromptResult:
		return result.MultiRoundTripResult
	case *mcp.ReadResourceResult:
		return result.MultiRoundTripResult
	default:
		return mcp.MultiRoundTripResult{}
	}
}

// askOlderCaller sends elicitation/create on the response stream of the request
// that ctx belongs to. The question is withdrawn if the call ends first.
func (c *Client) askOlderCaller(ctx context.Context, call *forwardedCall, params mcp.ElicitationParams) elicitationAnswer {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(call.ctx, cancel)()

	request := mcp.ElicitationRequest{Params: params}
	request.Method = string(mcp.MethodElicitationCreate)
	result, err := c.mcpServer.RequestElicitation(ctx, request)
	return elicitationAnswer{result: result, err: err}
}

// elicitationHTTPClient returns the HTTP client for a streamable-http
// downstream whose questions are passed on. Like mcp-go's default client, which it
// replaces, it follows redirects only within an origin.
func elicitationHTTPClient() *http.Client {
	return &http.Client{
		Transport: answerTransport{base: http.DefaultTransport},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return transport.ErrTooManyRedirects
			}
			if from := via[0].URL; from.Scheme != req.URL.Scheme || from.Host != req.URL.Host {
				return transport.ErrCrossOriginRedirect
			}
			return nil
		},
	}
}

// answerTransport lets a person take longer than 30 seconds. mcp-go starts that
// timer when a question arrives and posts the answer under what is left of it, so
// a later answer would never be sent. The call itself has no deadline (see
// withRequestTimeout), so a request of a call that has one is such an answer. It
// gets its own time, and is not tied to the call either: the downstream can finish
// the call before it has confirmed the answer. When the answer is lost the call
// ends, since the downstream would wait for it for ever.
type answerTransport struct {
	base http.RoundTripper
}

// answerTimeout bounds the delivery of an answer.
const answerTimeout = 30 * time.Second

func (t answerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	call := forwardedCallFrom(req.Context())
	if _, timed := req.Context().Deadline(); !timed || call == nil {
		return t.base.RoundTrip(req)
	}
	ctx, cancel := context.WithCancel(context.WithoutCancel(req.Context()))
	time.AfterFunc(answerTimeout, cancel)
	resp, err := t.base.RoundTrip(req.WithContext(ctx))
	switch {
	case err != nil:
		call.cancel(fmt.Errorf("the answer did not reach the downstream: %w", err))
	case resp.StatusCode >= 300 && resp.StatusCode != http.StatusBadRequest:
		// A bad request is one that the downstream no longer waits for.
		call.cancel(fmt.Errorf("the downstream refused the answer: %s", resp.Status))
	}
	return resp, err
}
