package proxy

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
)

type route struct {
	mcpServer *server.MCPServer
	handler   http.Handler
}

func newRoute(name string, proxy *config.Proxy) (*route, error) {
	if proxy == nil {
		return nil, errors.New("server config is required")
	}
	serverOpts := []server.ServerOption{
		// The proxy does not forward resources/subscribe nor emit
		// resources/updated, so only listChanged is advertised.
		server.WithResourceCapabilities(false, true),
		// tools/list_changed and prompts/list_changed are emitted when a
		// downstream's list_changed notification re-registers the catalog.
		server.WithToolCapabilities(true),
		server.WithPromptCapabilities(true),
		server.WithRecovery(),
		server.WithHooks(&server.Hooks{}),
	}
	mcpServer := server.NewMCPServer(
		name,
		proxy.Version,
		serverOpts...,
	)

	var handler http.Handler

	// mcp-go's own DNS-rebinding guard is disabled on both handlers: it only
	// accepts loopback Host values, which breaks the common case of a reverse
	// proxy on the same host forwarding its public Host to a loopback listener.
	// hostGuardMiddleware in http.go enforces the same protection but also
	// allows the mcpProxy.baseURL host.
	switch proxy.Type {
	case config.ProxySSE:
		handler = server.NewSSEServer(
			mcpServer,
			server.WithStaticBasePath(config.ServerRoute(name)),
			server.WithBaseURL(proxy.BaseURL),
			server.WithSSEDisableLocalhostProtection(true),
		)
	case config.ProxyStreamableHTTP:
		handler = server.NewStreamableHTTPServer(
			mcpServer,
			server.WithStateLess(true),
			server.WithDisableLocalhostProtection(true),
		)
	default:
		return nil, fmt.Errorf("unknown server type: %s", proxy.Type)
	}
	return &route{
		mcpServer: mcpServer,
		handler:   handler,
	}, nil
}
