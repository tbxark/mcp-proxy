package oauth

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/testutil"
)

func TestOAuthCallbackServer(t *testing.T) {
	t.Parallel()

	callbacks := make(chan url.Values, 1)
	srv, err := startCallbackServer("127.0.0.1:0", "/oauth/callback", "expected-state", callbacks)
	if err != nil {
		t.Fatalf("start callback server: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	client := &http.Client{Timeout: 2 * time.Second}
	endpoint := "http://" + srv.Addr + "/oauth/callback"

	response, err := client.Get("http://" + srv.Addr + "/other")
	if err != nil {
		t.Fatalf("unexpected-path callback: %v", err)
	}
	closeResponse(t, response)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("unexpected-path status = %d, want %d", response.StatusCode, http.StatusNotFound)
	}

	request, err := http.NewRequest(http.MethodPost, endpoint, nil)
	if err != nil {
		t.Fatalf("create POST request: %v", err)
	}
	response, err = client.Do(request)
	if err != nil {
		t.Fatalf("POST callback: %v", err)
	}
	closeResponse(t, response)
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want %d", response.StatusCode, http.StatusMethodNotAllowed)
	}

	response, err = client.Get(endpoint + "?state=wrong&code=ignored")
	if err != nil {
		t.Fatalf("invalid-state callback: %v", err)
	}
	closeResponse(t, response)
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid-state status = %d, want %d", response.StatusCode, http.StatusBadRequest)
	}
	select {
	case callback := <-callbacks:
		t.Fatalf("invalid state consumed callback: %#v", callback)
	default:
	}

	query := url.Values{"state": {"expected-state"}, "code": {"test-code"}}
	response, err = client.Get(endpoint + "?" + query.Encode())
	if err != nil {
		t.Fatalf("valid callback: %v", err)
	}
	closeResponse(t, response)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("valid callback status = %d, want %d", response.StatusCode, http.StatusOK)
	}

	select {
	case callback := <-callbacks:
		if callback.Get("code") != "test-code" || callback.Get("state") != "expected-state" {
			t.Fatalf("callback = %#v", callback)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for callback")
	}

	response, err = client.Get(endpoint + "?" + query.Encode())
	if err != nil {
		t.Fatalf("duplicate callback: %v", err)
	}
	closeResponse(t, response)
	if response.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate callback status = %d, want %d", response.StatusCode, http.StatusConflict)
	}
}

func TestOAuthCallbackServerFailsWhenAddressInUse(t *testing.T) {
	t.Parallel()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve address: %v", err)
	}
	defer func() { _ = listener.Close() }()

	_, err = startCallbackServer(listener.Addr().String(), "/callback", "state", make(chan url.Values, 1))
	if err == nil {
		t.Fatal("start callback server succeeded on an address already in use")
	}
}

// -authorize reuses a saved dynamically registered client only when it was
// registered for the configured redirect URI. Otherwise it registers a new
// one, from clean credentials, and leaves the saved one in place until the
// provider has approved the sign-in.
func TestAuthorizeReplacesStaleRegisteredClient(t *testing.T) {
	testutil.UserConfigDir(t)
	const serverName = "remote"
	const first = "http://localhost:8090/oauth/callback"
	const second = "http://localhost:8090/callback"

	type registration struct {
		RedirectURIs []string `json:"redirect_uris"`
		AuthMethod   string   `json:"token_endpoint_auth_method"`
	}
	var registrations atomic.Int32
	var lastRegistration atomic.Pointer[registration]
	mux := http.NewServeMux()
	authServer := httptest.NewServer(mux)
	t.Cleanup(authServer.Close)
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer":                 authServer.URL,
			"authorization_endpoint": authServer.URL + "/authorize",
			"token_endpoint":         authServer.URL + "/token",
			"registration_endpoint":  authServer.URL + "/register",
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var request registration
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		lastRegistration.Store(&request)
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"client_id":"client-%d","client_secret":"secret","token_endpoint_auth_method":"client_secret_basic"}`, registrations.Add(1))
	})

	// authorize does what -authorize does before it opens the browser. It
	// returns the client ID the handler ends with and whether that client
	// still has to be saved.
	authorize := func(conf config.OAuth) (string, bool) {
		t.Helper()
		conf.AuthServerMetadataURL = authServer.URL + "/.well-known/oauth-authorization-server"
		credentials, err := NewForLogin(serverName, &conf)
		if err != nil {
			t.Fatalf("saved client needs replacing: %v", err)
		}
		oauthConfig, err := credentials.TransportConfig()
		if err != nil {
			t.Fatalf("build OAuth config: %v", err)
		}
		handler := transport.NewOAuthHandler(oauthConfig)
		saveOnApproval, err := credentials.ensureRegisteredClient(t.Context(), handler)
		if err != nil {
			t.Fatalf("ensure registered client: %v", err)
		}
		return handler.GetClientID(), saveOnApproval
	}
	savedClient := func() registeredClient {
		t.Helper()
		saved, ok, err := (storage{name: serverName}).readRegisteredClient()
		if err != nil || !ok {
			t.Fatalf("read saved client: ok=%v err=%v", ok, err)
		}
		return saved
	}

	if got, pending := authorize(config.OAuth{RedirectURI: first}); got != "client-1" || pending {
		t.Fatalf("first run: client = %q pending = %v, want client-1 saved at once", got, pending)
	}
	reloaded, err := New(serverName, &config.OAuth{RedirectURI: first}).TransportConfig()
	if err != nil || reloaded.TokenEndpointAuthMethod != "client_secret_basic" {
		t.Fatalf("registered auth method after reload = %q, %v", reloaded.TokenEndpointAuthMethod, err)
	}
	if reloaded.CredentialsIssuer != authServer.URL {
		t.Fatalf("registered client issuer after reload = %q, want %q", reloaded.CredentialsIssuer, authServer.URL)
	}
	if got, _ := authorize(config.OAuth{RedirectURI: first}); got != "client-1" {
		t.Fatalf("same redirect URI: client = %q, want the saved client-1", got)
	}

	// A changed redirect URI gets a new client. It is registered like a first
	// one, without the old client's secret, and the saved client stays until
	// the sign-in is approved, so an abandoned sign-in changes nothing.
	if got, pending := authorize(config.OAuth{RedirectURI: second}); got != "client-2" || !pending {
		t.Fatalf("changed redirect URI: client = %q pending = %v, want a new client-2 not yet saved", got, pending)
	}
	if request := lastRegistration.Load(); len(request.RedirectURIs) != 1 || request.RedirectURIs[0] != second || request.AuthMethod != "none" {
		t.Fatalf("replacement registration = %+v, want redirect URI %q and auth method none", *request, second)
	}
	if saved := savedClient(); saved.ClientID != "client-1" || saved.RedirectURI != first {
		t.Fatalf("saved client before approval = %+v, want client-1 registered with %q", saved, first)
	}

	// A clientId in the config is used as it is, even when it equals a saved
	// client that was registered with another redirect URI.
	if got, pending := authorize(config.OAuth{ClientID: "client-1", RedirectURI: second}); got != "client-1" || pending {
		t.Fatalf("configured clientId: client = %q pending = %v, want client-1 kept", got, pending)
	}

	// A client saved before the redirect URI was recorded is replaced too.
	path, err := (storage{name: serverName}).clientPath()
	if err != nil {
		t.Fatalf("client path: %v", err)
	}
	writeFile(t, path, `{"clientId":"legacy"}`)
	if got, pending := authorize(config.OAuth{RedirectURI: first}); got != "client-3" || !pending {
		t.Fatalf("client file without redirect URI: client = %q pending = %v, want a new client-3 not yet saved", got, pending)
	}
	if got := registrations.Load(); got != 3 {
		t.Fatalf("registrations = %d, want 3", got)
	}
}

func closeResponse(t *testing.T, response *http.Response) {
	t.Helper()
	_, _ = io.Copy(io.Discard, response.Body)
	if err := response.Body.Close(); err != nil {
		t.Fatalf("close response body: %v", err)
	}
}

// -authorize returns the first Start/Initialize failure unchanged when
// it is not an auth-required error, so main.go logs it. It must be redacted.
func TestAuthorizeInteractivelyRedactsNonAuthError(t *testing.T) {
	t.Parallel()

	urlErr := &url.Error{Op: "Post", URL: "https://mcp.example.com/mcp?key=AUTH_SECRET", Err: errors.New("refused")}
	got := New("server", &config.OAuth{}).Authorize(t.Context(), urlErr)
	if got == nil {
		t.Fatal("expected the non-auth error to be returned")
	}
	if strings.Contains(got.Error(), "AUTH_SECRET") {
		t.Fatalf("-authorize pass-through leaked the credential: %s", got)
	}
}
