package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

type registration struct {
	redirect string
	secret   string
	basic    bool
}

type grant struct {
	client, resource, challenge string
}

type accessToken struct {
	resource string
	expires  time.Time
}

type provider struct {
	base       string
	initialTTL int

	mu             sync.Mutex
	clients        map[string]registration
	codes, refresh map[string]grant
	access         map[string]accessToken
}

func newProvider(base, staticRedirect string, initialTTL int) *provider {
	p := &provider{
		base: base, initialTTL: initialTTL,
		clients: make(map[string]registration), codes: make(map[string]grant),
		refresh: make(map[string]grant), access: make(map[string]accessToken),
	}
	if staticRedirect != "" {
		p.clients["fixture-static"] = registration{redirect: staticRedirect, secret: "fixture-secret"}
	}
	return p
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (p *provider) resourceMetadata(w http.ResponseWriter, r *http.Request) {
	endpoint := r.PathValue("endpoint")
	if endpoint != "mcp" && endpoint != "sse" {
		http.NotFound(w, r)
		return
	}
	respond(w, http.StatusOK, map[string]any{
		"resource":              p.base + "/" + endpoint,
		"authorization_servers": []string{p.base + "/issuer"},
		"scopes_supported":      []string{"tools:read"},
	})
}

func (p *provider) metadata(w http.ResponseWriter, _ *http.Request) {
	respond(w, http.StatusOK, map[string]any{
		"issuer":                                         p.base + "/issuer",
		"authorization_endpoint":                         p.base + "/authorize",
		"token_endpoint":                                 p.base + "/token",
		"registration_endpoint":                          p.base + "/register",
		"response_types_supported":                       []string{"code"},
		"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":               []string{"S256"},
		"token_endpoint_auth_methods_supported":          []string{"client_secret_post", "client_secret_basic"},
		"authorization_response_iss_parameter_supported": true,
	})
}

func validRedirect(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if u.Scheme != "http" || u.User != nil || u.Path == "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") {
		return false
	}
	port, err := strconv.ParseUint(u.Port(), 10, 16)
	if err != nil || port == 0 {
		return false
	}
	return u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"
}

// Assign Basic to dynamic clients even though metadata advertises both
// methods. A proxy that forgets the registration cannot refresh after restart.
func (p *provider) register(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Redirects []string `json:"redirect_uris"`
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req) != nil || len(req.Redirects) != 1 || !validRedirect(req.Redirects[0]) {
		respond(w, http.StatusBadRequest, map[string]string{"error": "invalid_redirect_uri"})
		return
	}
	id, secret := rand.Text(), rand.Text()
	p.mu.Lock()
	p.clients[id] = registration{redirect: req.Redirects[0], secret: secret, basic: true}
	p.mu.Unlock()
	respond(w, http.StatusCreated, map[string]string{"client_id": id, "client_secret": secret, "token_endpoint_auth_method": "client_secret_basic"})
}

func (p *provider) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	g := grant{client: q.Get("client_id"), resource: q.Get("resource"), challenge: q.Get("code_challenge")}
	p.mu.Lock()
	c, ok := p.clients[g.client]
	p.mu.Unlock()
	// The static client can go straight to the configured issuer metadata,
	// skipping the protected resource metadata that supplies this value.
	validResource := g.resource == p.base+"/mcp" || g.resource == p.base+"/sse" ||
		(g.client == "fixture-static" && g.resource == "")
	if !ok || q.Get("redirect_uri") != c.redirect || q.Get("response_type") != "code" || q.Get("state") == "" ||
		q.Get("scope") != "tools:read" || g.challenge == "" || q.Get("code_challenge_method") != "S256" || !validResource {
		http.Error(w, "invalid authorization request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprint(w, `<!doctype html><title>Test OAuth</title><form method="post">
			Allow access to the local MCP fixture as fixture-user?
			<button name="decision" value="allow">Allow</button>
			<button name="decision" value="deny">Deny</button></form>`)
		return
	}
	params := url.Values{"state": {q.Get("state")}, "iss": {p.base + "/issuer"}}
	switch r.PostFormValue("decision") {
	case "allow":
		code := rand.Text()
		p.mu.Lock()
		p.codes[code] = g
		p.mu.Unlock()
		params.Set("code", code)
	case "deny":
		params.Set("error", "access_denied")
	default:
		http.Error(w, "missing consent decision", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, c.redirect+"?"+params.Encode(), http.StatusSeeOther)
}

func (p *provider) token(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	if err := r.ParseForm(); err != nil {
		respond(w, http.StatusBadRequest, map[string]string{"error": "invalid_request"})
		return
	}
	id, secret, basic := r.BasicAuth()
	if !basic {
		id, secret = r.PostFormValue("client_id"), r.PostFormValue("client_secret")
	}
	p.mu.Lock()
	c, ok := p.clients[id]
	p.mu.Unlock()
	if !ok || c.secret != secret || c.basic != basic {
		respond(w, http.StatusUnauthorized, map[string]string{"error": "invalid_client"})
		return
	}
	var g grant
	ttl := 3600
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		code := r.PostFormValue("code")
		p.mu.Lock()
		g, ok = p.codes[code]
		delete(p.codes, code)
		p.mu.Unlock()
		sum := sha256.Sum256([]byte(r.PostFormValue("code_verifier")))
		ok = ok && c.redirect == r.PostFormValue("redirect_uri") && g.challenge == base64.RawURLEncoding.EncodeToString(sum[:])
		ttl = p.initialTTL
	case "refresh_token":
		token := r.PostFormValue("refresh_token")
		p.mu.Lock()
		g, ok = p.refresh[token]
		delete(p.refresh, token)
		p.mu.Unlock()
	default:
		respond(w, http.StatusBadRequest, map[string]string{"error": "unsupported_grant_type"})
		return
	}
	if !ok || g.client != id || g.resource != r.PostFormValue("resource") {
		respond(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	access, refresh := rand.Text(), rand.Text()
	p.mu.Lock()
	p.access[access] = accessToken{resource: g.resource, expires: time.Now().Add(time.Duration(ttl) * time.Second)}
	p.refresh[refresh] = g
	p.mu.Unlock()
	respond(w, http.StatusOK, map[string]any{
		"access_token": access, "refresh_token": refresh, "token_type": "Bearer", "expires_in": ttl, "scope": "tools:read",
	})
}

func (p *provider) protect(path string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		access, bearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		p.mu.Lock()
		token, ok := p.access[access]
		p.mu.Unlock()
		if !bearer || !ok || time.Now().After(token.expires) || (token.resource != "" && token.resource != p.base+path) {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf("Bearer resource_metadata=%q", p.base+"/.well-known/oauth-protected-resource"+path))
			http.Error(w, "token required", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}
