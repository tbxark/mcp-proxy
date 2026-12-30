package e2e

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests drive the command line the way an operator does: flag dispatch,
// the -check-config and -auth-status reports, and their exit statuses.

func TestProxyCLI(t *testing.T) {
	skipShort(t)
	t.Parallel()

	validConfig, _ := stdioConfig(t, "streamable-http")

	t.Run("help does not load a config", func(t *testing.T) {
		t.Parallel()
		_, log, err := runCLI(t, "-config", "/nonexistent/config.json", "-help")
		checkExit(t, err, 0, log)
		for _, flag := range []string{"-authorize", "-migrate-oauth", "-doctor", "-config-origin"} {
			if !strings.Contains(log, flag) {
				t.Errorf("help omitted %s", flag)
			}
		}
	})

	t.Run("version", func(t *testing.T) {
		t.Parallel()

		stdout, _, err := runCLI(t, "-version")
		if err != nil {
			t.Fatalf("-version: %v", err)
		}
		if strings.TrimSpace(stdout) == "" {
			t.Error("-version printed nothing")
		}
	})

	t.Run("check-config accepts a valid config", func(t *testing.T) {
		t.Parallel()

		stdout, stderr, err := runCLI(t, "-check-config", "-config", validConfig)
		if err != nil {
			t.Fatalf("-check-config: %v\n%s", err, stderr)
		}
		// "fixture" and the disabled "off" server both count as configured.
		if !strings.Contains(stdout, "Config OK: 2 MCP server(s)") {
			t.Errorf("-check-config stdout = %q, want the OK summary", stdout)
		}
	})

	// A server name with a parent segment would escape the proxy's base path,
	// so it has to be rejected before the daemon ever starts.
	t.Run("check-config rejects a route-escaping server name", func(t *testing.T) {
		t.Parallel()

		bad := writeConfig(t, `{
  "mcpProxy": {
    "baseURL": "http://127.0.0.1:9999",
    "addr": "127.0.0.1:9999",
    "name": "p",
    "version": "1",
    "type": "streamable-http"
  },
  "mcpServers": {"../escape": {"command": "true"}}
}`)
		_, stderr, err := runCLI(t, "-check-config", "-config", bad)
		if err == nil {
			t.Fatal("-check-config accepted a server name containing a parent segment")
		}
		if !strings.Contains(stderr, "clean relative path") {
			t.Errorf("stderr = %q, want the route validation error", stderr)
		}
	})

	// A bare number reads as seconds to most people, so durations are strings
	// only and a number is rejected.
	t.Run("check-config rejects a numeric timeout", func(t *testing.T) {
		t.Parallel()

		bad := writeConfig(t, `{
  "mcpProxy": {
    "baseURL": "http://127.0.0.1:9999",
    "addr": "127.0.0.1:9999",
    "name": "p",
    "version": "1",
    "type": "streamable-http"
  },
  "mcpServers": {
    "remote": {"transportType": "streamable-http", "url": "https://example.com/mcp", "timeout": 30}
  }
}`)
		_, stderr, err := runCLI(t, "-check-config", "-config", bad)
		if err == nil {
			t.Fatal("-check-config accepted a numeric timeout")
		}
		if !strings.Contains(stderr, "duration must be a string like") {
			t.Errorf("stderr = %q, want the duration-string error", stderr)
		}
	})

	t.Run("check-config rejects a missing file", func(t *testing.T) {
		t.Parallel()

		if _, _, err := runCLI(t, "-check-config", "-config", "/nonexistent/config.json"); err == nil {
			t.Fatal("-check-config accepted a missing config file")
		}
	})

	// -auth-status is local-only, so it must succeed without any network.
	t.Run("auth-status reports every server", func(t *testing.T) {
		t.Parallel()

		stdout, stderr, err := runCLI(t, "-auth-status", "-config", validConfig)
		if err != nil {
			t.Fatalf("-auth-status: %v\n%s", err, stderr)
		}
		for _, want := range []string{"NAME", "fixture", "off", "stdio", "no auth"} {
			if !strings.Contains(stdout, want) {
				t.Errorf("-auth-status output missing %q:\n%s", want, stdout)
			}
		}
	})
}

func TestInvalidAuthCommands(t *testing.T) {
	skipShort(t)
	t.Parallel()
	config := writeConfig(t, `{
		"mcpProxy":{"baseURL":"http://127.0.0.1:9999","addr":"127.0.0.1:9999","name":"p","version":"1"},
		"mcpServers":{
			"local":{"command":"/nonexistent"},
			"remote":{"url":"http://127.0.0.1:9998/mcp","headers":{"Authorization":"Bearer ${EMPTY_TOKEN}"}}
		}
	}`)
	env := append(proxyEnv(t.TempDir()), "EMPTY_TOKEN=", "PATH=")
	for _, tc := range []struct {
		args []string
		exit int
		want string
	}{
		{[]string{"-authorize", "missing"}, 1, "no server named"},
		{[]string{"-authorize", "local"}, 1, "stdio server"},
		{[]string{"-authorize", "remote"}, 1, "no oauth config"},
		{[]string{"-migrate-oauth", "remote"}, 1, "select an OAuth server"},
		{[]string{"-migrate-oauth", "remote", "-doctor"}, 2, "must be run separately"},
		{[]string{"-auth-status"}, 1, "MISSING (Authorization empty"},
	} {
		out, log, err := env.runCLI(t, append([]string{"-config", config}, tc.args...)...)
		checkExit(t, err, tc.exit, log)
		if !strings.Contains(out+log, tc.want) {
			t.Errorf("%v: expected %q, got %s%s", tc.args, tc.want, out, log)
		}
	}
}

// A cached header can look valid locally even when the remote has revoked
// it. Only -doctor should contact the enabled remote servers.
func TestDoctorChecksStaticHeadersLive(t *testing.T) {
	skipShort(t)
	t.Parallel()

	handler, path := newDownstreamHandler("streamable-http", newEchoMCPServer())
	var accepted, rejected, unexpected atomic.Int32
	downstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer active-secret":
			accepted.Add(1)
			handler.ServeHTTP(w, r)
		case "Bearer revoked-secret":
			rejected.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		default:
			unexpected.Add(1)
			http.Error(w, "unexpected request", http.StatusForbidden)
		}
	}))
	t.Cleanup(downstream.Close)
	config := writeConfig(t, fmt.Sprintf(`{
		"mcpProxy":{"baseURL":"http://127.0.0.1:9999","addr":"127.0.0.1:9999","name":"p","version":"1"},
		"mcpServers":{
			"active":{"transportType":"streamable-http","url":"%[1]s","headers":{"Authorization":"Bearer active-secret"}},
			"revoked":{"transportType":"streamable-http","url":"%[1]s?key=query-secret","headers":{"Authorization":"Bearer revoked-secret"}},
			"off":{"transportType":"streamable-http","url":"%[1]s","options":{"disabled":true}},
			"local":{"command":"/nonexistent/never-run-by-doctor"}
		}
	}`, downstream.URL+path))
	out, log, err := runCLI(t, "-config", config, "-auth-status")
	checkExit(t, err, 0, log)
	if strings.Count(out, "ok (header value present)") != 2 || accepted.Load()+rejected.Load()+unexpected.Load() != 0 {
		t.Fatalf("expected a local check of both headers without network calls:\n%s", out)
	}
	out, log, err = runCLI(t, "-config", config, "-doctor")
	checkExit(t, err, 1, log)
	if accepted.Load() == 0 || rejected.Load() == 0 || unexpected.Load() != 0 {
		t.Fatalf("requests accepted=%d rejected=%d unexpected=%d", accepted.Load(), rejected.Load(), unexpected.Load())
	}
	for name, want := range map[string]string{"active": "ok (connected)", "revoked": "FAILED", "off": "disabled (skipped)", "local": "skipped"} {
		if !strings.Contains(reportLine(out, name), want) {
			t.Errorf("expected %q for %s in report:\n%s", want, name, out)
		}
	}
	if strings.Contains(out+log, "-secret") {
		t.Fatal("a credential appeared in the doctor report or logs")
	}
}

func reportLine(report, name string) string {
	for line := range strings.Lines(report) {
		if strings.HasPrefix(line, name+" ") {
			return line
		}
	}
	return ""
}

// A downstream server that cannot start must not take the whole proxy down:
// creating a stdio client spawns the subprocess, so a missing command fails
// before the connection is ever attempted.
func TestBrokenServerDoesNotStopTheProxy(t *testing.T) {
	skipShort(t)
	t.Parallel()

	addr := freeAddr(t)
	fixture := filepath.ToSlash(buildFixture(t))
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "`+testGracePeriod+`"
  },
  "mcpServers": {
    "broken": {"command": "/nonexistent/definitely-not-a-real-command"},
    "fixture": {"command": "%[2]s"}
  }
}`, addr, fixture))

	// startProxy waits for readiness, so reaching this line is the assertion.
	proxy := startProxy(t, configPath, addr)

	if got := proxy.get(t, "/broken/mcp"); got != http.StatusNotFound {
		t.Errorf("broken server route = %d, want 404 (it must never be mounted)", got)
	}
	mcpClient := proxy.connect(t, "streamable-http", "fixture")
	if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "still up"}); got != "still up" {
		t.Errorf("echo through the working server = %q, want %q", got, "still up")
	}
	proxy.stop(t)
}

// ...unless that server set panicIfInvalid, which stays fatal for the process.
func TestPanicIfInvalidStopsTheProxy(t *testing.T) {
	skipShort(t)
	t.Parallel()

	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http"
  },
  "mcpServers": {
    "broken": {
      "command": "/nonexistent/definitely-not-a-real-command",
      "options": {"panicIfInvalid": true}
    }
  }
}`, addr))

	_, stderr, err := runCLI(t, "-config", configPath)
	if err == nil {
		t.Fatal("proxy exited 0 with a fatal client failure, want a non-zero status")
	}
	if !strings.Contains(stderr, "failed to initialize clients") {
		t.Errorf("stderr = %q, want the client failure reason", stderr)
	}
}

func TestFatalStartupCancelsOtherRetries(t *testing.T) {
	skipShort(t)
	t.Parallel()
	addr := freeAddr(t)
	config := writeConfig(t, fmt.Sprintf(`{
	  "mcpProxy": {"baseURL":"http://%[1]s","addr":"%[1]s","name":"p","version":"1"},
	  "mcpServers": {
	    "optional": {"command":"/nonexistent/optional","options":{"autoReconnect":true}},
	    "required": {"command":"/nonexistent/required","options":{"panicIfInvalid":true}}
	  }
	}`, addr))
	p := launchProxy(t, config, addr)
	select {
	case err := <-p.done:
		p.stopped = true
		if err == nil || !strings.Contains(p.stderr.String(), "failed to initialize clients") {
			t.Fatalf("wanted fatal initialization error, got %v\n%s", err, p.stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("fatal client failure blocked by optional retry loop\n%s", p.stderr.String())
	}
}

// A command installed after startup should become available on the next
// retry. Stdio starts its subprocess during downstream creation, before
// the MCP handshake.
func TestAutoReconnectRetriesStdioCommandThatAppearsLater(t *testing.T) {
	skipShort(t)
	t.Parallel()

	// The command the proxy is configured with, created only after startup.
	fixture := buildFixture(t)
	script := filepath.Join(t.TempDir(), "later-server")
	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http", "startupGracePeriod": "1s"
  },
  "mcpServers": {
    "later": {
      "command": %[2]q,
      "options": {"autoReconnect": true, "reconnectInterval": "100ms"}
    }
  }
}`, addr, filepath.ToSlash(script)))

	proxy := launchProxy(t, configPath, addr)

	// The command does not exist yet, so the route is not mounted and the proxy
	// names itself unavailable rather than ready.
	proxy.waitForReadyBody(t, http.StatusServiceUnavailable, `"status":"unavailable"`)

	// Create the command; the retry loop must find it and mount the route.
	if err := os.Symlink(fixture, script); err != nil {
		t.Fatal(err)
	}

	proxy.waitForReady(t)
	mcpClient := proxy.connect(t, "streamable-http", "later")
	// The stdio fixture echoes the message back verbatim.
	if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "late"}); got != "late" {
		t.Errorf("echo after the command appeared = %q, want %q", got, "late")
	}
}

// panicIfInvalid is checked before autoReconnect, so a server with both must
// still abort startup rather than being retried in the background.
func TestPanicIfInvalidTakesPrecedenceOverAutoReconnect(t *testing.T) {
	skipShort(t)
	t.Parallel()

	addr := freeAddr(t)
	configPath := writeConfig(t, fmt.Sprintf(`{
  "mcpProxy": {
    "baseURL": "http://%[1]s", "addr": "%[1]s", "name": "p", "version": "1",
    "type": "streamable-http"
  },
  "mcpServers": {
    "broken": {
      "command": "/nonexistent/definitely-not-a-real-command",
      "options": {"panicIfInvalid": true, "autoReconnect": true, "reconnectInterval": "50ms"}
    }
  }
}`, addr))

	_, stderr, err := runCLI(t, "-config", configPath)
	if err == nil {
		t.Fatalf("proxy exited 0 with panicIfInvalid and a broken client, want a non-zero status\n%s", stderr)
	}
	if strings.Contains(stderr, "Retrying client creation") {
		t.Errorf("panicIfInvalid must not be retried in the background\n%s", stderr)
	}
}
