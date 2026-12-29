package e2e

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// These tests cover what a downstream sends on its own over stdio, where every
// caller of the proxy shares one pipe and nothing in a question says whose call
// it belongs to. The other transports are covered by the package's unit tests.

// eraConfigTemplate mounts the fixture twice: as a server of today, and as one
// that predates protocol version 2026-07-28.
const eraConfigTemplate = `{
  "mcpProxy": {
    "baseURL": "http://%[1]s",
    "addr": "%[1]s",
    "name": "integration-proxy",
    "version": "9.9.9",
    "type": "streamable-http",
    "startupGracePeriod": "` + testGracePeriod + `",
    "options": {
      "logEnabled": true,
      "pingInterval": "` + testPingInterval + `",
      "forwardElicitation": true,
      "authTokens": ["${MCP_PROXY_TEST_TOKEN}"]
    }
  },
  "mcpServers": {
    "modern": {"command": "%[2]s", "timeout": "` + testStdioTimeout + `"},
    "legacy": {"command": "%[2]s", "timeout": "` + testStdioTimeout + `", "env": {"MCP_PROXY_TEST_LEGACY": "1"}}
  }
}`

func startEraProxy(t *testing.T) *proxy {
	t.Helper()

	addr := freeAddr(t)
	return startProxy(t, writeConfig(t, fmt.Sprintf(eraConfigTemplate, addr, filepath.ToSlash(buildFixture(t)))), addr)
}

// approver approves what it is asked under its own name, once release is closed.
type approver struct {
	name    string
	release chan struct{}
	asked   chan string
}

func newApprover(name string) *approver {
	return &approver{name: name, release: make(chan struct{}), asked: make(chan string, 10)}
}

func (a *approver) Elicit(ctx context.Context, request mcp.ElicitationRequest) (*mcp.ElicitationResult, error) {
	a.asked <- request.Params.Message
	select {
	case <-a.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return &mcp.ElicitationResult{ElicitationResponse: mcp.ElicitationResponse{
		Action:  mcp.ElicitationResponseActionAccept,
		Content: map[string]any{"by": a.name},
	}}, nil
}

// connect connects the approver to a route on the given protocol version.
func (a *approver) connect(t *testing.T, p *proxy, name, version string) *client.Client {
	t.Helper()

	conn, err := transport.NewStreamableHTTP(p.baseURL+mcpPath("streamable-http", name),
		transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + testAuthToken}))
	if err != nil {
		t.Fatalf("create transport: %v", err)
	}
	mcpClient := client.NewClient(conn, client.WithElicitationHandler(a), client.WithProtocolVersion(version))
	t.Cleanup(func() { _ = mcpClient.Close() })
	ctx := testContext(t)
	if err := mcpClient.Start(ctx); err != nil {
		t.Fatalf("start client: %v", err)
	}
	if _, err := mcpClient.Initialize(ctx, mcp.InitializeRequest{}); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return mcpClient
}

func waitForQuestion(t *testing.T, a *approver, want string) {
	t.Helper()

	select {
	case got := <-a.asked:
		if got != want {
			t.Fatalf("%s was asked about %q, want %q", a.name, got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("%s was not asked within 10s", a.name)
	}
}

// A question takes longer to answer than the server's timeout allows for a
// request, and the keepalive probe comes round many times meanwhile. Neither may
// cost the caller its answer.
func TestStdioQuestionReachesTheCaller(t *testing.T) {
	skipShort(t)
	t.Parallel()

	timeout, err := time.ParseDuration(testStdioTimeout)
	if err != nil {
		t.Fatalf("parse timeout: %v", err)
	}
	p := startEraProxy(t)
	for _, version := range []string{mcp.LATEST_PROTOCOL_VERSION, mcp.LATEST_LEGACY_PROTOCOL_VERSION} {
		for _, server := range []string{"modern", "legacy"} {
			// Not parallel: two questions at once are refused on stdio.
			t.Run(server+" server, caller on "+version, func(t *testing.T) {
				alice := newApprover("alice")
				mcpClient := alice.connect(t, p, server, version)
				time.AfterFunc(timeout+500*time.Millisecond, func() { close(alice.release) })
				if got := callToolText(t, mcpClient, "approve", map[string]any{"what": "deploy"}); got != "deploy: accept by alice" {
					t.Errorf("approve = %q, want the answer of alice", got)
				}
				waitForQuestion(t, alice, "deploy")
			})
		}
	}
}

// With two calls in progress on one pipe, nobody can tell whose question it is.
// It has to be refused rather than put to the wrong user, and the question that
// was open before must not suffer from it.
func TestStdioQuestionIsRefusedWhileAnotherCallRuns(t *testing.T) {
	skipShort(t)
	t.Parallel()

	for _, version := range []string{mcp.LATEST_PROTOCOL_VERSION, mcp.LATEST_LEGACY_PROTOCOL_VERSION} {
		t.Run("callers on "+version, func(t *testing.T) {
			t.Parallel()

			p := startEraProxy(t)
			alice, bob := newApprover("alice"), newApprover("bob")
			aliceClient, bobClient := alice.connect(t, p, "legacy", version), bob.connect(t, p, "legacy", version)

			var call sync.WaitGroup
			call.Go(func() {
				request := mcp.CallToolRequest{}
				request.Params.Name = "approve"
				request.Params.Arguments = map[string]any{"what": "alice's order"}
				result, err := aliceClient.CallTool(testContext(t), request)
				if err != nil || resultText(t, result) != "alice's order: accept by alice" {
					t.Errorf("alice's call = %+v, %v; want her own answer", result, err)
				}
			})
			waitForQuestion(t, alice, "alice's order")

			// A call that asks nothing is not held up by an open question.
			if got := callToolText(t, bobClient, "echo", map[string]any{"message": "hi"}); got != "hi" {
				t.Errorf("echo during a question = %q, want %q", got, "hi")
			}
			if result, err := callTool(t, bobClient, "approve", map[string]any{"what": "bob's order"}); err == nil && !result.IsError {
				t.Errorf("bob's call = %q, want an error", resultText(t, result))
			}
			close(alice.release)
			call.Wait()
			if len(alice.asked) != 0 || len(bob.asked) != 0 {
				t.Errorf("%d more question(s) for alice and %d for bob, want none", len(alice.asked), len(bob.asked))
			}

			// On its own the same call goes through.
			close(bob.release)
			if got := callToolText(t, bobClient, "approve", map[string]any{"what": "bob's order"}); got != "bob's order: accept by bob" {
				t.Errorf("bob's call = %q, want his own answer", got)
			}
			waitForQuestion(t, bob, "bob's order")
		})
	}
}

// A stdio downstream announces a changed catalog like any other.
func TestStdioListChangedRefreshesCatalog(t *testing.T) {
	skipShort(t)
	t.Parallel()

	p := startEraProxy(t)
	for _, server := range []string{"modern", "legacy"} {
		t.Run(server, func(t *testing.T) {
			t.Parallel()

			mcpClient := p.connect(t, "streamable-http", server)
			callToolText(t, mcpClient, "grow", nil)
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
				listed, err := mcpClient.ListTools(testContext(t), mcp.ListToolsRequest{})
				if err != nil {
					t.Fatalf("list tools: %v", err)
				}
				if slices.ContainsFunc(listed.Tools, func(tool mcp.Tool) bool { return tool.Name == "grown" }) {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the added tool did not reach the proxy catalog within 10s\n%s", p.stderr.String())
				}
			}
		})
	}
}
