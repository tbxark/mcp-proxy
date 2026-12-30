package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// Both the fixture and -authorize announce a URL on stdout. Wait for a
// complete line before connecting and surface early exits immediately.
func (p *process) firstLine(t *testing.T) string {
	t.Helper()
	deadline := time.NewTimer(15 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-p.done:
			p.stopped = true
			t.Fatalf("exited before printing URL: %v\n%s", err, p.stderr.String())
		case <-deadline.C:
			t.Fatalf("timed out waiting for URL\n%s", p.stderr.String())
		case <-tick.C:
			if line, _, ok := strings.Cut(p.stdout.String(), "\n"); ok {
				return strings.TrimSpace(line)
			}
		}
	}
}

func startOAuthServer(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command(buildBinary(t, oauthPkg, "oauth-server"), args...)
	cmd.Env = proxyEnv(t.TempDir())
	base := launchProcess(t, cmd).firstLine(t)
	if !strings.HasPrefix(base, "http://127.0.0.1:") {
		t.Fatal("expected loopback OAuth server")
	}
	return base
}

type oauthTest struct {
	home, base, config, addr, redirect string
	env                                environment
}

type oauthFlow struct {
	transport string
	static    bool
}

func newOAuthTest(t *testing.T, args ...string) *oauthTest {
	t.Helper()
	return oauthFlow{transport: "streamable-http"}.start(t, args...)
}

func (flow oauthFlow) start(t *testing.T, args ...string) *oauthTest {
	t.Helper()
	home := t.TempDir()
	// Only this subprocess family has an empty PATH. It cannot launch
	// open/xdg-open on a developer's desktop. Use the printed URL instead.
	test := &oauthTest{home: home, env: append(proxyEnv(home), "PATH="), addr: freeAddr(t)}
	callback := "http://" + freeAddr(t)
	test.redirect = callback + "/oauth/callback"
	extra := ""
	endpoint := "/mcp"
	if flow.transport == "sse" {
		endpoint = "/sse"
	}
	if flow.static {
		// Exercise the headless callbackListen flow through a real reverse proxy.
		target, err := url.Parse(callback)
		if err != nil {
			t.Fatal(err)
		}
		gateway := httptest.NewServer(httputil.NewSingleHostReverseProxy(target))
		t.Cleanup(gateway.Close)
		test.redirect = gateway.URL + "/oauth/callback"
		args = append(args, "-static-redirect", test.redirect)
		extra = fmt.Sprintf(`,"callbackListen":%q,"clientId":"fixture-static","clientSecret":"fixture-secret"`, target.Host)
	}
	test.base = startOAuthServer(t, args...)
	if flow.static && flow.transport == "sse" {
		extra += fmt.Sprintf(`,"authServerMetadataUrl":%q`, test.base+"/.well-known/oauth-authorization-server/issuer")
	}
	test.config = writeConfig(t, fmt.Sprintf(`{
		"mcpProxy":{"addr":"%[1]s","baseURL":"http://%[1]s","name":"proxy","version":"1",
			"options":{"authTokens":["%[2]s"]}},
		"mcpServers":{"secured":{"transportType":%[3]q,"url":%[4]q,
			"oauth":{"redirectUri":%[5]q,"scopes":["tools:read"]%[6]s}}}
	}`, test.addr, testAuthToken, flow.transport, test.base+endpoint, test.redirect, extra))
	return test
}

func (o *oauthTest) cli(t *testing.T, wantExit int, args ...string) string {
	t.Helper()
	out, log, err := o.env.runCLI(t, append([]string{"-config", o.config}, args...)...)
	checkExit(t, err, wantExit, log)
	return out
}

// Follow the actual consent form and redirect with a bounded local HTTP
// client. Keep redirects manual so a bad URL cannot send the test off-host.
func (o *oauthTest) authorize(t *testing.T, decision string, edit func(url.Values), wantExit int) string {
	t.Helper()
	cmd := exec.Command(buildProxy(t), "-config", o.config, "-authorize", "secured")
	cmd.Env = o.env
	p := launchProcess(t, cmd)
	raw, ok := strings.CutPrefix(p.firstLine(t), "Open this URL to authorize: ")
	if !ok || !strings.HasPrefix(raw, o.base+"/authorize?") {
		t.Fatal("expected the local consent URL")
	}
	browser := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(target string, want int) {
		t.Helper()
		resp, err := browser.Get(target)
		if err != nil {
			t.Fatalf("browser request: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || len(body) == 0 {
			t.Fatalf("incomplete browser response from %s: %v", resp.Request.URL.Path, err)
		}
		if resp.StatusCode != want {
			t.Fatalf("GET %s: %d, want %d", resp.Request.URL.Path, resp.StatusCode, want)
		}
	}
	get(raw, http.StatusOK)
	resp, err := browser.PostForm(raw, url.Values{"decision": {decision}})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		t.Fatalf("consent status = %d", resp.StatusCode)
	}
	location, err := resp.Location()
	if err != nil || !strings.HasPrefix(location.String(), o.redirect+"?") {
		t.Fatalf("unexpected consent redirect: %v", err)
	}
	// An unrelated callback must not consume the real one.
	get(o.redirect+"?state=wrong&code=unused", http.StatusBadRequest)
	q := location.Query()
	if edit != nil {
		edit(q)
	}
	get(o.redirect+"?"+q.Encode(), http.StatusOK)
	select {
	case err := <-p.done:
		p.stopped = true
		checkExit(t, err, wantExit, p.stderr.String())
	case <-time.After(10 * time.Second):
		t.Fatalf("authorization did not finish\n%s", p.stderr.String())
	}
	log := p.stderr.String()
	for _, secret := range []string{q.Get("state"), q.Get("code"), "fixture-secret"} {
		if secret != "" && strings.Contains(log, secret) {
			t.Fatal("authorization state, code or client secret appeared in logs")
		}
	}
	return log
}

func (o *oauthTest) store() string {
	dir := o.home
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(dir, "Library", "Application Support")
	}
	return filepath.Join(dir, "mcp-proxy", "oauth")
}

type issuedToken struct {
	Access  string    `json:"access_token"`
	Refresh string    `json:"refresh_token"`
	Expires time.Time `json:"expires_at"`
	Issuer  string    `json:"issuer"`
}

func (o *oauthTest) credentialDir(t *testing.T) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(o.store(), "v2", "*", "token.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected one OAuth token file, got %d: %v", len(files), err)
	}
	return filepath.Dir(files[0])
}

func checkPrivate(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != mode {
		t.Errorf("%s has permissions %o, want %o", filepath.Base(path), info.Mode().Perm(), mode)
	}
}

func (o *oauthTest) token(t *testing.T) issuedToken {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(o.credentialDir(t), "token.json"))
	if err != nil {
		t.Fatal(err)
	}
	var tok issuedToken
	if err := json.Unmarshal(data, &tok); err != nil {
		t.Fatal(err)
	}
	if tok.Access == "" || tok.Refresh == "" || tok.Issuer != o.base+"/issuer" || tok.Expires.IsZero() {
		t.Fatal("incomplete issued token")
	}
	return tok
}

func (o *oauthTest) checkDaemon(t *testing.T) {
	t.Helper()
	p := o.env.launchProxy(t, o.config, o.addr)
	p.waitForReady(t)
	c := p.connect(t, "streamable-http", "secured")
	if got := callToolText(t, c, "whoami", nil); got != "fixture-user" {
		t.Errorf("whoami = %q", got)
	}
	p.stop(t)
}
