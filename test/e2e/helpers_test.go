package e2e

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testAuthToken = "integration-test-token"
	testEnvValue  = "value-from-config"

	// Binaries are compiled once for the whole package; building them per
	// test would dominate the runtime.
	proxyPkg   = "../.."
	fixturePkg = "../../testdata/stdio-server"
	oauthPkg   = "../../testdata/oauth-server"

	// The proxy's own defaults are 30s. Configs here shorten them so a test can
	// watch readiness change instead of waiting half a minute.
	testPingInterval = "200ms"
	testGracePeriod  = "1s"
	// testStdioTimeout bounds a single downstream stdio request. It is short so
	// a wedged call fails fast in tests, but far longer than any fixture tool
	// legitimately takes.
	testStdioTimeout = "3s"
)

// configTemplate mirrors what a user would write by hand. The auth token comes
// from an env var so config loading's ${VAR} expansion is exercised too.
const configTemplate = `{
  "mcpProxy": {
    "baseURL": "http://%[1]s",
    "addr": "%[1]s",
    "name": "integration-proxy",
    "version": "9.9.9",
    "type": "%[2]s",
    "startupGracePeriod": "` + testGracePeriod + `",
    "options": {
      "logEnabled": true,
      "pingInterval": "` + testPingInterval + `",
      "authTokens": ["${MCP_PROXY_TEST_TOKEN}"]
    }
  },
  "mcpServers": {
    "fixture": {
      "command": "%[3]s",
      "env": {"MCP_PROXY_TEST_ENV": "%[4]s"},
      "timeout": "` + testStdioTimeout + `",
      "options": {
        "toolFilter": {"mode": "block", "list": ["blocked"]}
      }
    },
    "off": {
      "command": "%[3]s",
      "options": {"disabled": true}
    }
  }
}`

// binaries are compiled on first use and shared by every test, so they outlive
// any single t.TempDir. TestMain removes the directory at the end of the run.
var builds struct {
	sync.Mutex
	dir   string
	byPkg map[string]string
}

func TestMain(m *testing.M) {
	code := m.Run()
	if builds.dir != "" {
		_ = os.RemoveAll(builds.dir)
	}
	os.Exit(code)
}

// buildBinary compiles a package once per test run and returns its path.
func buildBinary(t *testing.T, pkg, name string) string {
	t.Helper()

	builds.Lock()
	defer builds.Unlock()
	if path, ok := builds.byPkg[pkg]; ok {
		return path
	}
	if builds.dir == "" {
		dir, err := os.MkdirTemp("", "mcp-proxy-e2e")
		if err != nil {
			t.Fatalf("temp dir: %v", err)
		}
		builds.dir = dir
	}

	binary := filepath.Join(builds.dir, name)
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	out, err := exec.Command("go", "build", "-mod=readonly", "-o", binary, pkg).CombinedOutput()
	if err != nil {
		t.Fatalf("build %s: %v\n%s", pkg, err, out)
	}
	if builds.byPkg == nil {
		builds.byPkg = map[string]string{}
	}
	builds.byPkg[pkg] = binary
	return binary
}

func buildProxy(t *testing.T) string   { return buildBinary(t, proxyPkg, "mcp-proxy") }
func buildFixture(t *testing.T) string { return buildBinary(t, fixturePkg, "stdio-server") }

// freeAddr reserves a loopback port and releases it again: the proxy binds an
// address from its config, so the port has to be chosen up front.
func freeAddr(t *testing.T) string {
	t.Helper()

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("release port: %v", err)
	}
	return addr
}

func writeConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// stdioConfig writes a config with the stdio fixture mounted at "fixture" and a
// disabled server at "off", and returns its path and the proxy's address.
func stdioConfig(t *testing.T, serverType string) (string, string) {
	t.Helper()

	addr := freeAddr(t)
	fixture := filepath.ToSlash(buildFixture(t))
	return writeConfig(t, fmt.Sprintf(configTemplate, addr, serverType, fixture, testEnvValue)), addr
}

// runCLI runs the proxy binary and returns its stdout and stderr. A non-nil
// error means a non-zero exit status.
func runCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()

	return proxyEnv(t.TempDir()).runCLI(t, args...)
}

func (env environment) runCLI(t *testing.T, args ...string) (string, string, error) {
	t.Helper()
	binary := buildProxy(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = env
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("CLI did not exit: %v\n%s", ctx.Err(), stderr.String())
	}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		t.Fatalf("run %v: %v", args, err)
	}
	return stdout.String(), stderr.String(), err
}

func checkExit(t *testing.T, err error, want int, log string) {
	t.Helper()
	if err == nil && want == 0 {
		return
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == want {
		return
	}
	t.Fatalf("expected exit %d, got %v\n%s", want, err, log)
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// assertPortReleased confirms the graceful shutdown actually closed the
// listener rather than just exiting.
func assertPortReleased(t *testing.T, addr string) {
	t.Helper()

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("port %s still bound after shutdown: %v", addr, err)
	}
	_ = listener.Close()
}

func skipShort(t *testing.T) {
	t.Helper()

	if testing.Short() {
		t.Skip("end-to-end test builds binaries and spawns processes")
	}
}
