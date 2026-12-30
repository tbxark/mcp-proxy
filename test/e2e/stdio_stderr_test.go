package e2e

import (
	"strings"
	"testing"
)

// The SDK drains stderr even when debug logging is off. Fill the pipe and
// verify that both the noisy tool and a subsequent request finish.
func TestStdioStderrDoesNotDeadlock(t *testing.T) {
	skipShort(t)
	t.Parallel()

	for _, level := range []string{"info", "debug"} {
		t.Run(level, func(t *testing.T) {
			t.Parallel()
			configPath, addr := stdioConfig(t, "streamable-http")
			proxy := launchProxy(t, configPath, addr, "-log-level", level)
			proxy.waitForReady(t)
			mcpClient := proxy.connect(t, "streamable-http", "fixture")

			if got := callToolText(t, mcpClient, "noisy_stderr", map[string]any{"kilobytes": 256}); got != "wrote 256KB to stderr" {
				t.Fatalf("noisy_stderr result = %q", got)
			}
			if got := callToolText(t, mcpClient, "echo", map[string]any{"message": "alive"}); got != "alive" {
				t.Fatalf("echo after heavy stderr output = %q", got)
			}
			if level == "debug" {
				proxy.waitForLog(t, "Downstream stderr", 1)
			}
			proxy.stop(t)
			if logged := strings.Contains(proxy.stderr.String(), strings.Repeat("x", 128)); logged != (level == "debug") {
				t.Errorf("stderr payload logged at level %s: %v", level, logged)
			}
		})
	}
}
