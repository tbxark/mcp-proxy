package proxy

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/tbxark/optional-go"

	"github.com/tbxark/mcp-proxy/internal/config"
)

func TestStartHTTPServerReturnsListenError(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve address: %v", err)
	}
	defer func() { _ = listener.Close() }()

	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("started a downstream before reserving the proxy listener")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer remote.Close()

	cfg := &config.Config{
		Proxy: &config.Proxy{
			BaseURL: "http://" + listener.Addr().String(),
			Addr:    listener.Addr().String(),
			Name:    "test",
			Version: "test",
			Type:    config.ProxyStreamableHTTP,
			Options: &config.Options{},
		},
		Servers: map[string]*config.Server{"test": {URL: remote.URL}},
	}

	err = Serve(t.Context(), cfg)
	if err == nil || !strings.Contains(err.Error(), "HTTP server failed") {
		t.Fatalf("Serve error = %v, want listen failure", err)
	}
}

// A downstream that needs interactive OAuth cannot connect until someone runs
// `mcp-proxy -authorize`, so autoReconnect must stop retrying it instead of
// hammering the provider every interval. The classifier has to see through the
// oauthAwareError wrapping.
func TestPermanentStartupErrorClassification(t *testing.T) {
	t.Parallel()

	oauthErr := &transport.OAuthAuthorizationRequiredError{}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "oauth authorization required", err: oauthErr, want: true},
		{name: "wrapped by oauthAwareError", err: oauthAwareError("srv", oauthErr), want: true},
		{name: "plain transport error", err: transport.NewError(errors.New("connection refused")), want: false},
		{name: "nil", err: nil, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := permanentStartupError(tt.err); got != tt.want {
				t.Errorf("permanentStartupError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// The fatal startup path returns the transport error to main, which logs it. It must be redacted there too.
func TestFatalStartupErrorIsRedacted(t *testing.T) {
	t.Parallel()

	urlErr := &url.Error{Op: "Post", URL: "https://mcp.example.com/mcp?key=FATAL_SECRET", Err: errors.New("refused")}

	panicIfInvalid := optional.NewField(true)

	fatal := startupFailed("test", &config.Server{Options: &config.Options{PanicIfInvalid: panicIfInvalid}}, urlErr)
	if fatal == nil {
		t.Fatal("panicIfInvalid should make the failure fatal")
	}
	if strings.Contains(fatal.Error(), "FATAL_SECRET") {
		t.Fatalf("the fatal startup error still carries the credential: %s", fatal)
	}
	if _, ok := errors.AsType[*url.Error](fatal); !ok {
		t.Error("redaction must preserve the url.Error in the chain")
	}

	// Without panicIfInvalid the failure is not fatal at all.
	if got := startupFailed("test", &config.Server{Options: &config.Options{}}, urlErr); got != nil {
		t.Errorf("a non-fatal startup error should return nil, got %v", got)
	}
}
