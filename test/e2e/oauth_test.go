package e2e

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestOAuthAuthorization(t *testing.T) {
	skipShort(t)
	t.Parallel()
	for name, flow := range map[string]oauthFlow{
		"dynamic/http": {transport: "streamable-http"},
		"dynamic/sse":  {transport: "sse"},
		"static/http":  {transport: "streamable-http", static: true},
		"static/sse":   {transport: "sse", static: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o := flow.start(t)
			if out := o.cli(t, 1, "-doctor"); !strings.Contains(out, "NOT AUTHORIZED") || !strings.Contains(out, "-authorize secured") {
				t.Fatalf("before approval: %s", out)
			}
			o.authorize(t, "allow", nil, 0)
			tok := o.token(t)
			dir := o.credentialDir(t)
			checkPrivate(t, dir, 0700)
			checkPrivate(t, filepath.Join(dir, "token.json"), 0600)
			registration := filepath.Join(dir, "client.json")
			if !flow.static {
				checkPrivate(t, registration, 0600)
			} else if _, err := os.Stat(registration); !os.IsNotExist(err) {
				t.Errorf("static credentials should not create client.json: %v", err)
			}
			if out := o.cli(t, 0, "-auth-status"); !strings.Contains(out, "ok (expires in") {
				t.Fatalf("after approval: %s", out)
			}
			if out := o.cli(t, 0, "-doctor"); !strings.Contains(out, "ok (connected)") {
				t.Fatalf("live check: %s", out)
			}
			if out := o.cli(t, 0, "-authorize", "secured"); strings.Contains(out, "Open this URL") {
				t.Fatal("valid credentials prompted for consent again")
			}
			o.checkDaemon(t)
			// The same server name in another config cannot reuse this grant.
			other := *o
			other.config = writeConfig(t, string(readFile(t, o.config)))
			if out := other.cli(t, 1, "-auth-status"); !strings.Contains(out, "NOT AUTHORIZED") {
				t.Fatalf("different config reused a credential: %s", out)
			}
			if got := o.token(t); got != tok {
				t.Fatal("unexpired credentials changed during checks")
			}
		})
	}
}

func TestOAuthCallbackRejection(t *testing.T) {
	skipShort(t)
	t.Parallel()
	for _, tc := range []struct {
		name, decision, want string
		edit                 func(url.Values)
	}{
		{"denied", "deny", "access_denied", nil},
		{"invalid grant", "allow", "invalid_grant", func(q url.Values) { q.Set("code", "not-issued") }},
		{"wrong issuer", "allow", "issuer", func(q url.Values) { q.Set("iss", "https://unrelated.invalid") }},
		{"missing required issuer", "allow", "issuer", func(q url.Values) { q.Del("iss") }},
		{"repeated code", "allow", "repeats", func(q url.Values) { q.Add("code", "second") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o := newOAuthTest(t)
			log := o.authorize(t, tc.decision, tc.edit, 1)
			if !strings.Contains(log, tc.want) {
				t.Fatalf("expected %q in %s", tc.want, log)
			}
			if out := o.cli(t, 1, "-auth-status"); !strings.Contains(out, "NOT AUTHORIZED") {
				t.Fatalf("unexpected cached credential: %s", out)
			}
		})
	}
}

// Wait for the lifetime actually issued by the fixture, without rewriting
// the token store or guessing when the SDK will try an early refresh.
func waitForExpiry(t *testing.T, token issuedToken) {
	t.Helper()
	remaining := time.Until(token.Expires)
	if remaining > 5*time.Second {
		t.Fatalf("expected a short-lived token, remaining %v", remaining)
	}
	time.Sleep(remaining)
}

func assertRotated(t *testing.T, old, next issuedToken) {
	t.Helper()
	if old.Access == next.Access || old.Refresh == next.Refresh || !next.Expires.After(time.Now()) {
		t.Fatal("expected a new unexpired access token and a rotated refresh token")
	}
}

func TestOAuthLiveRefresh(t *testing.T) {
	skipShort(t)
	t.Parallel()
	for _, flow := range []oauthFlow{{transport: "streamable-http"}, {transport: "sse", static: true}} {
		t.Run(flow.transport, func(t *testing.T) {
			t.Parallel()
			o := flow.start(t, "-initial-ttl=4")
			o.authorize(t, "allow", nil, 0)
			first := o.token(t)
			p := o.env.launchProxy(t, o.config, o.addr)
			p.waitForReady(t)
			c := p.connect(t, "streamable-http", "secured")
			if o.token(t) != first {
				t.Fatal("token already refreshed at startup, cannot exercise live refresh")
			}
			waitForExpiry(t, first)
			// Contending requests must share the refresh. The provider consumes
			// refresh tokens on first use, so a second exchange would fail.
			t.Run("expired", func(t *testing.T) {
				for i := range 4 {
					t.Run(fmt.Sprint(i), func(t *testing.T) {
						t.Parallel()
						if got := callToolText(t, c, "whoami", nil); got != "fixture-user" {
							t.Fatalf("after expiry: %s", got)
						}
					})
				}
			})
			assertRotated(t, first, o.token(t))
			p.stop(t)
			o.checkDaemon(t)
		})
	}
}

func TestOAuthMigrationAndDoctorRefresh(t *testing.T) {
	skipShort(t)
	t.Parallel()
	o := newOAuthTest(t, "-initial-ttl=2")
	o.authorize(t, "allow", nil, 0)
	first := o.token(t)
	// Reproduce an older installation with a real client registration
	// and token pair, then run the upgrade commands in a separate home.
	original := *o
	src := o.credentialDir(t)
	o.home = t.TempDir()
	o.env = append(proxyEnv(o.home), "PATH=")
	if err := os.MkdirAll(o.store(), 0700); err != nil {
		t.Fatal(err)
	}
	for from, to := range map[string]string{"client.json": "secured@client.json", "token.json": "secured.json"} {
		if err := os.WriteFile(filepath.Join(o.store(), to), readFile(t, filepath.Join(src, from)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if out := o.cli(t, 1, "-auth-status"); !strings.Contains(out, "NOT AUTHORIZED") {
		t.Fatalf("before migration: %s", out)
	}
	o.cli(t, 0, "-migrate-oauth", "secured")
	if got := o.token(t); got != first {
		t.Fatal("migration changed issued credential")
	}
	waitForExpiry(t, first)
	if out := o.cli(t, 1, "-auth-status"); !strings.Contains(out, "EXPIRED") {
		t.Fatalf("cached status: %s", out)
	}
	if got := o.token(t); got != first {
		t.Fatal("offline status must not refresh the token")
	}
	if out := o.cli(t, 0, "-doctor"); !strings.Contains(out, "ok (connected)") || !strings.Contains(out, "ok (expires in") {
		t.Fatalf("after refresh: %s", out)
	}
	second := o.token(t)
	assertRotated(t, first, second)
	o.cli(t, 1, "-migrate-oauth", "secured")
	if got := o.token(t); got != second {
		t.Fatal("repeated migration replaced rotated credentials")
	}
	// The original installation now holds an already consumed refresh
	// token. A live check must request a new grant without opening a browser.
	if out := original.cli(t, 1, "-doctor"); !strings.Contains(out, "NOT AUTHORIZED") || !strings.Contains(out, "-authorize secured") {
		t.Fatalf("expected a reauthorization hint for the obsolete grant: %s", out)
	}
	o.checkDaemon(t)
}

func TestOAuthDamagedCache(t *testing.T) {
	skipShort(t)
	t.Parallel()
	o := newOAuthTest(t)
	o.authorize(t, "allow", nil, 0)
	first := o.token(t)
	path := filepath.Join(o.credentialDir(t), "token.json")
	contents := readFile(t, path)
	if err := os.WriteFile(path, contents[:len(contents)/2], 0600); err != nil {
		t.Fatal(err)
	}
	if out := o.cli(t, 1, "-auth-status"); !strings.Contains(out, "error reading token") || strings.Contains(out, first.Access) {
		t.Fatal("expected a diagnostic without the damaged credential")
	}
	var partial map[string]json.RawMessage
	if err := json.Unmarshal(contents, &partial); err != nil {
		t.Fatal(err)
	}
	delete(partial, "access_token")
	data, err := json.Marshal(partial)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if out := o.cli(t, 1, "-auth-status"); !strings.Contains(out, "MISSING ACCESS TOKEN") {
		t.Fatalf("status of partial credential: %s", out)
	}
	if out := o.cli(t, 0, "-doctor"); !strings.Contains(out, "ok (connected)") {
		t.Fatalf("live recovery with refresh token: %s", out)
	}
	assertRotated(t, first, o.token(t))
	o.checkDaemon(t)
}

func TestOAuthReplacementAfterRedirectChange(t *testing.T) {
	skipShort(t)
	t.Parallel()
	o := newOAuthTest(t)
	o.authorize(t, "allow", nil, 0)
	first := o.token(t)
	clientFile := filepath.Join(o.credentialDir(t), "client.json")
	client := string(readFile(t, clientFile))
	previous := o.redirect
	o.redirect = "http://" + freeAddr(t) + "/new-callback"
	config := strings.Replace(string(readFile(t, o.config)), previous, o.redirect, 1)
	if err := os.WriteFile(o.config, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	o.authorize(t, "deny", nil, 1)
	if got := o.token(t); got != first || string(readFile(t, clientFile)) != client {
		t.Fatal("denial replaced the working grant")
	}
	o.checkDaemon(t)
	o.authorize(t, "allow", nil, 0)
	assertRotated(t, first, o.token(t))
	if string(readFile(t, clientFile)) == client {
		t.Fatal("new token retained the previous client registration")
	}
	o.checkDaemon(t)
}
