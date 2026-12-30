package e2e

import (
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// proxy is a running mcp-proxy process.
type proxy struct {
	baseURL string
	*process
}

type process struct {
	cmd     *exec.Cmd
	stdout  syncBuffer
	done    chan error
	stderr  syncBuffer
	stopped bool
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startProxy runs the proxy binary against configPath, waits until /_readyz
// reports ready, and stops it on cleanup.
func startProxy(t *testing.T, configPath, addr string) *proxy {
	t.Helper()

	p := launchProxy(t, configPath, addr)
	p.waitForReady(t)
	return p
}

// launchProxy is startProxy without the wait, for tests that assert on a proxy
// which never becomes ready.
func launchProxy(t *testing.T, configPath, addr string, args ...string) *proxy {
	t.Helper()
	return proxyEnv(t.TempDir()).launchProxy(t, configPath, addr, args...)
}

// CLI invocations and a daemon may deliberately share one isolated home.
// No child process should ever read or write the operator's OAuth store.
type environment []string

func proxyEnv(home string) environment {
	return append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+home, "AppData="+home,
		"MCP_PROXY_TEST_TOKEN="+testAuthToken)
}

func (env environment) launchProxy(t *testing.T, configPath, addr string, args ...string) *proxy {
	t.Helper()
	cmd := exec.Command(buildProxy(t), append([]string{"-config", configPath}, args...)...)
	cmd.Env = env
	return &proxy{baseURL: "http://" + addr, process: launchProcess(t, cmd)}
}

func launchProcess(t *testing.T, cmd *exec.Cmd) *process {
	t.Helper()
	p := &process{cmd: cmd, done: make(chan error, 1)}
	cmd.Stdout, cmd.Stderr = &p.stdout, &p.stderr
	cmd.WaitDelay = 3 * time.Second
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", filepath.Base(cmd.Path), err)
	}
	go func() { p.done <- cmd.Wait() }()
	t.Cleanup(func() { p.stop(t) })
	return p
}

// waitForReady polls /_readyz the way a container orchestrator would before
// routing traffic.
func (p *proxy) waitForReady(t *testing.T) {
	t.Helper()

	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-p.done:
			p.stopped = true
			t.Fatalf("proxy exited before becoming ready: %v\n%s", err, p.stderr.String())
		default:
		}
		if code, _ := p.ready(t); code == http.StatusOK {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("proxy did not become ready within 30s\n%s", p.stderr.String())
}

var probeClient = &http.Client{Timeout: 3 * time.Second}

// ready returns the status code and body of /_readyz. A connection error
// reports 0 so callers can poll a proxy that is not listening yet.
func (p *proxy) ready(t *testing.T) (int, string) {
	t.Helper()

	resp, err := probeClient.Get(p.baseURL + "/_readyz")
	if err != nil {
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /_readyz body: %v", err)
	}
	return resp.StatusCode, string(body)
}

// waitForReadyState polls until /_readyz returns want, and returns the body.
func (p *proxy) waitForReadyState(t *testing.T, want int) string {
	t.Helper()

	return p.waitForReadyBody(t, want, "")
}

// waitForReadyBody polls until /_readyz returns want with a body containing
// substr, so a test can wait for one 503 state rather than the first of them:
// "initializing" and "degraded" share a status code.
func (p *proxy) waitForReadyBody(t *testing.T, want int, substr string) string {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)
	var code int
	var body string
	for time.Now().Before(deadline) {
		if code, body = p.ready(t); code == want && strings.Contains(body, substr) {
			return body
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("/_readyz = %d %s, want %d containing %q", code, body, want, substr)
	return ""
}

func (p *proxy) get(t *testing.T, path string) int {
	t.Helper()

	resp, err := probeClient.Get(p.baseURL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func (p *process) waitForLog(t *testing.T, text string, count int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(25 * time.Millisecond) {
		if strings.Count(p.stderr.String(), text) >= count {
			return
		}
		select {
		case err := <-p.done:
			p.stopped = true
			t.Fatalf("process exited before %q: %v\n%s", text, err, p.stderr.String())
		default:
		}
	}
	t.Fatalf("timed out waiting for %q (%d times)\n%s", text, count, p.stderr.String())
}

// stop sends SIGTERM and asserts the proxy exits cleanly, which is how it is
// shut down in production.
func (p *process) stop(t *testing.T) {
	t.Helper()

	if p.stopped {
		return
	}
	p.stopped = true
	name := filepath.Base(p.cmd.Path)
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Errorf("signal %s: %v", name, err)
	}
	select {
	case err := <-p.done:
		if err != nil {
			t.Errorf("%s exited with %v, want a clean exit\n%s", name, err, p.stderr.String())
		}
	case <-time.After(15 * time.Second):
		_ = p.cmd.Process.Kill()
		t.Fatalf("%s did not exit within 15s of SIGTERM, killed: %v", name, <-p.done)
	}
}
