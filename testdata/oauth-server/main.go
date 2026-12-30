// Command oauth-server is a local OAuth issuer and protected MCP server
// for integration tests. All users and credentials are fictitious.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/signal"
	"syscall"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func main() {
	port := flag.Int("port", 0, "loopback port (0 picks a free port)")
	staticRedirect := flag.String("static-redirect", "", "register the test client fixture-static with this loopback redirect URI")
	initialTTL := flag.Int("initial-ttl", 3600, "lifetime in seconds of the first access token, before refresh")
	flag.Parse()
	if *initialTTL <= 0 || (*staticRedirect != "" && !validRedirect(*staticRedirect)) {
		log.Fatal("expected a positive token lifetime and a loopback redirect")
	}
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", *port))
	if err != nil {
		log.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	p := newProvider(base, *staticRedirect, *initialTTL)
	s := &http.Server{Handler: p.handler(), ReadHeaderTimeout: 5 * time.Second}
	// The harness reads the bound address before making any requests.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		_ = s.Close()
	}()
	fmt.Println(base)
	if err := s.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func (p *provider) handler() http.Handler {
	s := server.NewMCPServer("oauth-fixture", "1", server.WithToolCapabilities(false))
	s.AddTool(mcp.NewTool("whoami"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("fixture-user"), nil
	})

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/oauth-protected-resource/{endpoint}", p.resourceMetadata)
	mux.HandleFunc("GET /.well-known/oauth-authorization-server/issuer", p.metadata)
	mux.HandleFunc("POST /register", p.register)
	mux.HandleFunc("GET /authorize", p.authorize)
	mux.HandleFunc("POST /authorize", p.authorize)
	mux.HandleFunc("POST /token", p.token)
	mux.Handle("/mcp", p.protect("/mcp", server.NewStreamableHTTPServer(s, server.WithStateLess(true))))
	sse := p.protect("/sse", server.NewSSEServer(s))
	mux.Handle("/sse", sse)
	mux.Handle("/message", sse)
	return mux
}
