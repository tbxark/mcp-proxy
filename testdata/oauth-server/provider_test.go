package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestLoopbackRedirect(t *testing.T) {
	for _, host := range []string{"localhost", "127.0.0.1", "[::1]"} {
		if !validRedirect("http://" + host + ":9202/oauth/callback") {
			t.Errorf("rejected loopback host %q", host)
		}
	}
	for _, raw := range []string{
		"http://example.org:9202/callback", "http://127.0.0.1:9202@other.invalid/callback",
		"http://localhost/callback", "http://localhost:0/callback", "http://localhost:65536/callback",
		"http://localhost:9202/callback?x=y", "http://localhost:9202/callback#fragment", "://",
	} {
		if validRedirect(raw) {
			t.Errorf("accepted invalid redirect %q", raw)
		}
	}
}

// A permissive fixture would let a broken proxy pass its authorization
// tests. Exercise the negative cases that a working proxy never sends.
func TestProtectedEndpointsRequireBearer(t *testing.T) {
	const base = "http://127.0.0.1:9020"
	p := newProvider(base, "", 60)
	p.access["expired"] = accessToken{expires: time.Now().Add(-time.Minute)}
	p.access["wrong-resource"] = accessToken{resource: base + "/other", expires: time.Now().Add(time.Minute)}
	h := p.handler()
	for _, path := range []string{"/mcp", "/sse", "/message"} {
		for _, auth := range []string{"", "Bearer never-issued", "Bearer expired", "Bearer wrong-resource"} {
			req := httptest.NewRequest(http.MethodGet, base+path, nil)
			req.Header.Set("Authorization", auth)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			want := "/sse"
			if path == "/mcp" {
				want = path
			}
			if rec.Code != http.StatusUnauthorized || rec.Header().Get("WWW-Authenticate") != `Bearer resource_metadata="`+base+"/.well-known/oauth-protected-resource"+want+`"` {
				t.Errorf("%s: status %d challenge %q", path, rec.Code, rec.Header().Get("WWW-Authenticate"))
			}
		}
	}
}

func TestSingleUseGrants(t *testing.T) {
	const base = "http://127.0.0.1:9020"
	const callback = "http://127.0.0.1:9021/callback"
	h := newProvider(base, callback, 60).handler()
	post := func(path string, form url.Values, want int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, base+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Fatalf("POST %s: status %d, want %d", req.URL.Path, rec.Code, want)
		}
		return rec
	}
	const verifier = "a-test-verifier-long-enough-for-the-pkce-challenge"
	codeForm := func() url.Values {
		t.Helper()
		hash := sha256.Sum256([]byte(verifier))
		query := url.Values{
			"state": {"abc"}, "client_id": {"fixture-static"}, "response_type": {"code"},
			"redirect_uri": {callback}, "resource": {base + "/mcp"}, "scope": {"tools:read"},
			"code_challenge": {base64.RawURLEncoding.EncodeToString(hash[:])}, "code_challenge_method": {"S256"},
		}
		redirect := post("/authorize?"+query.Encode(), url.Values{"decision": {"allow"}}, http.StatusSeeOther)
		location, err := url.Parse(redirect.Header().Get("Location"))
		if err != nil || location.Query().Get("code") == "" {
			t.Fatal("fixture did not return a code")
		}
		return url.Values{"grant_type": {"authorization_code"}, "code": {location.Query().Get("code")},
			"client_id": {"fixture-static"}, "client_secret": {"fixture-secret"},
			"redirect_uri": {callback}, "resource": {base + "/mcp"}, "code_verifier": {verifier}}
	}
	for key, bad := range map[string]string{"redirect_uri": callback + "-other", "resource": base + "/sse", "code_verifier": "wrong"} {
		f := codeForm()
		f.Set(key, bad)
		post("/token", f, http.StatusBadRequest)
	}
	wrong := codeForm()
	wrong.Set("client_secret", "wrong")
	post("/token", wrong, http.StatusUnauthorized)
	redeem := func(f url.Values) string {
		t.Helper()
		rec := post("/token", f, http.StatusOK)
		var response struct {
			Refresh string `json:"refresh_token"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &response) != nil || response.Refresh == "" {
			t.Fatal("missing refresh token")
		}
		// Neither the authorization code nor a rotated refresh token can be used twice.
		rejected := post("/token", f, http.StatusBadRequest)
		var rejection struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(rejected.Body.Bytes(), &rejection) != nil || rejection.Error != "invalid_grant" {
			t.Fatal("did not reject consumed grant")
		}
		return response.Refresh
	}
	refresh := redeem(codeForm())
	rotated := redeem(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"client_id": {"fixture-static"}, "client_secret": {"fixture-secret"}, "resource": {base + "/mcp"}})
	if rotated == refresh {
		t.Fatal("fixture reused a refresh token")
	}
}
