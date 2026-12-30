package e2e

import (
	"context"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
)

// mcpPath is the route a proxied server is served at, which depends on the
// proxy's own transport.
func mcpPath(serverType, name string) string {
	if serverType == "sse" {
		return "/" + name + "/sse"
	}
	return "/" + name + "/mcp"
}

func (p *proxy) connect(t *testing.T, serverType, name string) *client.Client {
	t.Helper()

	endpoint := p.baseURL + mcpPath(serverType, name)
	headers := map[string]string{"Authorization": "Bearer " + testAuthToken}
	var (
		mcpClient *client.Client
		err       error
	)
	if serverType == "sse" {
		mcpClient, err = client.NewSSEMCPClient(endpoint, client.WithHeaders(headers))
	} else {
		mcpClient, err = client.NewStreamableHttpClient(endpoint, transport.WithHTTPHeaders(headers))
	}
	if err != nil {
		t.Fatalf("create %s client: %v", serverType, err)
	}
	t.Cleanup(func() { _ = mcpClient.Close() })

	ctx := testContext(t)
	if err := mcpClient.Start(ctx); err != nil {
		t.Fatalf("start %s client: %v", serverType, err)
	}

	initRequest := mcp.InitializeRequest{}
	initRequest.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initRequest.Params.ClientInfo = mcp.Implementation{Name: "e2e", Version: "1.0.0"}
	result, err := mcpClient.Initialize(ctx, initRequest)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if result.ServerInfo.Name != name {
		t.Errorf("server name = %q, want the proxy route name %q", result.ServerInfo.Name, name)
	}
	return mcpClient
}

func testContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func callTool(t *testing.T, mcpClient *client.Client, name string, args map[string]any) (*mcp.CallToolResult, error) {
	t.Helper()

	request := mcp.CallToolRequest{}
	request.Params.Name = name
	request.Params.Arguments = args
	return mcpClient.CallTool(testContext(t), request)
}

func callToolText(t *testing.T, mcpClient *client.Client, name string, args map[string]any) string {
	t.Helper()

	result, err := callTool(t, mcpClient, name, args)
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	if result.IsError {
		t.Fatalf("call %s returned an error result: %s", name, resultText(t, result))
	}
	return resultText(t, result)
}

func resultText(t *testing.T, result *mcp.CallToolResult) string {
	t.Helper()

	if len(result.Content) == 0 {
		t.Fatal("tool result has no content")
	}
	text, ok := mcp.AsTextContent(result.Content[0])
	if !ok {
		t.Fatalf("tool content type = %T, want text", result.Content[0])
	}
	return text.Text
}

func readResourceText(t *testing.T, mcpClient *client.Client, uri string) string {
	t.Helper()

	request := mcp.ReadResourceRequest{}
	request.Params.URI = uri
	result, err := mcpClient.ReadResource(testContext(t), request)
	if err != nil {
		t.Fatalf("read resource %s: %v", uri, err)
	}
	if len(result.Contents) == 0 {
		t.Fatalf("resource %s has no contents", uri)
	}
	contents, ok := mcp.AsTextResourceContents(result.Contents[0])
	if !ok {
		t.Fatalf("resource %s content type = %T, want text", uri, result.Contents[0])
	}
	return contents.Text
}
