package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// catalogTimeout bounds the tool/prompt/resource discovery half of one connect
// attempt. The transports carry no timeout of their own for these calls (the
// stdio and streamable-http clients have none by default), so without this a
// downstream that completes initialize and then goes silent mid-listing would
// leave the route unmounted forever and never reach the retry loop. It is far
// looser than connectTimeout because a large catalog is legitimately slow.
//
// Unit tests shorten the overall deadline here. End-to-end tests can
// configure a shorter per-request timeout for remote discovery.
var catalogTimeout = 60 * time.Second

// registerCatalogSafely runs fn and converts a panic caused by
// downstream-supplied catalog data into an error, so a malformed descriptor
// cannot take down the shared process before it serves any route.
func (c *downstream) registerCatalogSafely(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("Recovered from panic while registering downstream catalog",
				"client", c.name, "err", r, "stack", string(debug.Stack()))
			err = fmt.Errorf("downstream catalog registration panicked: %v", r)
		}
	}()
	return fn()
}

// Some downstreams return an empty capability set despite implementing
// list methods. Keep discovering their catalogs. A modern server with an
// explicit catalog can return HTTP 404 for unadvertised methods.
func advertisedCatalog(cl *client.Client) (mcp.ServerCapabilities, bool) {
	caps := cl.GetServerCapabilities()
	return caps, mcp.IsModernProtocol(cl.ProtocolVersion()) &&
		(caps.Tools != nil || caps.Prompts != nil || caps.Resources != nil)
}

func (c *downstream) addToolsToServer(ctx context.Context, cl *client.Client, mcpServer *server.MCPServer) error {
	if cl == nil {
		return errors.New("downstream is not connected")
	}
	if caps, known := advertisedCatalog(cl); known && caps.Tools == nil {
		mcpServer.SetTools()
		return nil
	}
	ctx, cancel := c.withRemoteTimeout(ctx)
	defer cancel()
	listed, err := cl.ListTools(ctx, mcp.ListToolsRequest{})
	if errors.Is(err, mcp.ErrMethodNotFound) {
		listed = &mcp.ListToolsResult{}
	} else if err != nil {
		return fmt.Errorf("list tools: %w", err)
	}
	if listed == nil {
		return errors.New("empty ListTools response")
	}
	filterFunc := toolFilterFunc(c.name, c.conf.Options)
	tools := make([]server.ServerTool, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		if !filterFunc(tool.Name) {
			continue
		}
		slog.Debug("Adding tool", "client", c.name, "tool", tool.Name)
		// The route has no tasks/* handlers. Drop execution metadata so
		// the SDK cannot dispatch a tool call as an unreadable task.
		tool.Execution = nil
		toolName := tool.Name
		tools = append(tools, server.ServerTool{Tool: tool, Handler: func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := c.callTool(ctx, request)
			if err != nil {
				slog.Error("Tool call failed", "client", c.name, "tool", toolName, "err", err)
			} else if result != nil && result.IsError {
				// A tool-level failure the downstream reported itself, not
				// a transport problem.
				slog.Warn("Tool call failed", "client", c.name, "tool", toolName, "isError", true)
			}
			return result, err
		}})
	}
	mcpServer.SetTools(tools...)

	return nil
}

func (c *downstream) addPromptsToServer(ctx context.Context, mcpServer *server.MCPServer) error {
	cl := c.getClient()
	if cl == nil {
		return errors.New("downstream is not connected")
	}
	if caps, known := advertisedCatalog(cl); known && caps.Prompts == nil {
		mcpServer.SetPrompts()
		return nil
	}
	ctx, cancel := c.withRemoteTimeout(ctx)
	defer cancel()
	listed, err := cl.ListPrompts(ctx, mcp.ListPromptsRequest{})
	if errors.Is(err, mcp.ErrMethodNotFound) {
		listed = &mcp.ListPromptsResult{}
	} else if err != nil {
		return fmt.Errorf("list prompts: %w", err)
	}
	if listed == nil {
		return errors.New("empty ListPrompts response")
	}
	filterFunc := promptFilterFunc(c.name, c.conf.Options)
	prompts := make([]server.ServerPrompt, 0, len(listed.Prompts))
	for _, prompt := range listed.Prompts {
		if !filterFunc(prompt.Name) {
			continue
		}
		slog.Debug("Adding prompt", "client", c.name, "prompt", prompt.Name)
		// Resolve the live client at call time so a reconnect is
		// transparent to the handler. The per-request bound is applied here
		// too: a stdio downstream shares one pipe for every request, so an
		// unanswered prompt wedges the whole route exactly as an unanswered
		// tool call would.
		prompts = append(prompts, server.ServerPrompt{Prompt: prompt, Handler: func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			request.Params.Meta = stripHopMeta(request.Params.Meta)
			return forward(ctx, c, &request.Params.MultiRoundTripParams, func(ctx context.Context, live *client.Client) (*mcp.GetPromptResult, error) {
				return live.GetPrompt(ctx, request)
			})
		}})
	}
	mcpServer.SetPrompts(prompts...)
	return nil
}

func (c *downstream) addResourcesToServer(ctx context.Context, mcpServer *server.MCPServer) error {
	cl := c.getClient()
	if cl == nil {
		return errors.New("downstream is not connected")
	}
	if caps, known := advertisedCatalog(cl); known && caps.Resources == nil {
		mcpServer.SetResources()
		return nil
	}
	ctx, cancel := c.withRemoteTimeout(ctx)
	defer cancel()
	listed, err := cl.ListResources(ctx, mcp.ListResourcesRequest{})
	if errors.Is(err, mcp.ErrMethodNotFound) {
		listed = &mcp.ListResourcesResult{}
	} else if err != nil {
		return fmt.Errorf("list resources: %w", err)
	}
	if listed == nil {
		return errors.New("empty ListResources response")
	}
	filterFunc := resourceFilterFunc(c.name, c.conf.Options)
	resources := make([]server.ServerResource, 0, len(listed.Resources))
	var hidden []string
	for _, resource := range listed.Resources {
		if !filterFunc(resource.URI, resource.Name) {
			hidden = append(hidden, resource.URI)
			continue
		}
		slog.Debug("Adding resource", "client", c.name, "resource", resource.Name)
		resources = append(resources, server.ServerResource{Resource: resource, Handler: c.readResource})
	}
	c.setBlockedURIs(hidden)
	mcpServer.SetResources(resources...)
	return nil
}

func (c *downstream) addResourceTemplatesToServer(ctx context.Context, mcpServer *server.MCPServer) error {
	cl := c.getClient()
	if cl == nil {
		return errors.New("downstream is not connected")
	}
	if caps, known := advertisedCatalog(cl); known && caps.Resources == nil {
		mcpServer.SetResourceTemplates()
		return nil
	}
	ctx, cancel := c.withRemoteTimeout(ctx)
	defer cancel()
	listed, err := cl.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
	if errors.Is(err, mcp.ErrMethodNotFound) {
		listed = &mcp.ListResourceTemplatesResult{}
	} else if err != nil {
		return fmt.Errorf("list resource templates: %w", err)
	}
	if listed == nil {
		return errors.New("empty ListResourceTemplates response")
	}
	filterFunc := resourceFilterFunc(c.name, c.conf.Options)
	resourceTemplates := make([]server.ServerResourceTemplate, 0, len(listed.ResourceTemplates))
	for _, resourceTemplate := range listed.ResourceTemplates {
		// A downstream that omits uriTemplate (or sends null) decodes to a
		// nil URITemplate, which mcp-go dereferences when it builds the
		// catalog key (entry.Template.URITemplate.Raw()). Registering it
		// panics the whole proxy - the shared process serves every route -
		// so a template without a usable URI template is skipped instead.
		if resourceTemplate.URITemplate == nil || resourceTemplate.URITemplate.Raw() == "" {
			slog.Warn("Skipping resource template without a uriTemplate", "client", c.name, "template", resourceTemplate.Name)
			continue
		}
		if !filterFunc(resourceTemplate.URITemplate.Raw(), resourceTemplate.Name) {
			continue
		}
		slog.Debug("Adding resource template", "client", c.name, "template", resourceTemplate.Name)
		resourceTemplates = append(resourceTemplates, server.ServerResourceTemplate{Template: resourceTemplate, Handler: c.readResource})
	}
	mcpServer.SetResourceTemplates(resourceTemplates...)
	return nil
}
