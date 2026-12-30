package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The keepalive period and the readiness grace period are configurable, and
// both fall back to a sane default.
func TestDurationOptionDefaults(t *testing.T) {
	t.Parallel()

	if got := (&Options{}).ProbeInterval(); got != defaultPingInterval {
		t.Errorf("unset pingInterval = %v, want %v", got, defaultPingInterval)
	}
	if got := (&Options{PingInterval: Duration(5 * time.Second)}).ProbeInterval(); got != 5*time.Second {
		t.Errorf("configured pingInterval = %v, want 5s", got)
	}
	if got := (&Proxy{}).StartupGrace(); got != defaultStartupGracePeriod {
		t.Errorf("unset startupGracePeriod = %v, want %v", got, defaultStartupGracePeriod)
	}
	if got := (&Proxy{StartupGracePeriod: Duration(time.Second)}).StartupGrace(); got != time.Second {
		t.Errorf("configured startupGracePeriod = %v, want 1s", got)
	}
	if got := (&Options{}).ReconnectDelay(); got != defaultReconnectInterval {
		t.Errorf("unset reconnectInterval = %v, want %v", got, defaultReconnectInterval)
	}
	if got := (&Options{ReconnectInterval: Duration(time.Second)}).ReconnectDelay(); got != time.Second {
		t.Errorf("configured reconnectInterval = %v, want 1s", got)
	}
}

// Auto-reconnect is opt-in: the default has to stay fail-once, because the
// health endpoints exist precisely so an orchestrator can restart the proxy.
func TestAutoReconnectDefaultsOff(t *testing.T) {
	t.Parallel()

	if (&Options{}).AutoReconnect.OrElse(false) {
		t.Error("autoReconnect must default to false")
	}
}

// Per-server options fall back to the mcpProxy defaults, which is how a global
// auth token or keepalive period is applied to every server.
func TestLoadInheritsProxyOptions(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.json")
	data := []byte(`{
		"mcpProxy": {
			"baseURL": "http://localhost:9090",
			"addr": ":9090",
			"name": "test",
			"version": "test",
			"type": "streamable-http",
			"options": {
				"authTokens": ["shared"],
				"logEnabled": true,
				"pingInterval": "5s",
				"autoReconnect": true,
				"reconnectInterval": "1s"
			}
		},
		"mcpServers": {
			"inherits": {"command": "server"},
			"public": {"command": "server", "options": {"authTokens": []}},
			"overrides": {
				"command": "server",
				"options": {"authTokens": ["own"], "pingInterval": "1s", "autoReconnect": false, "reconnectInterval": "2s"}
			}
		}
	}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	config, err := Load(path, LoadOptions{HTTPTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}

	public := config.Servers["public"]
	if public == nil || public.Options == nil {
		t.Fatal("mcpServers[public].options missing from loaded config")
	}
	if tokens := public.Options.AuthTokens; len(tokens) != 0 {
		t.Errorf("explicitly empty authTokens inherited %d tokens", len(tokens))
	}
	inheritsServer := config.Servers["inherits"]
	if inheritsServer == nil {
		t.Fatal("mcpServers[inherits] missing from loaded config")
	}
	inherits := inheritsServer.Options
	if inherits == nil {
		t.Fatal("mcpServers[inherits].options missing from loaded config")
	}
	if len(inherits.AuthTokens) != 1 || inherits.AuthTokens[0] != "shared" {
		t.Errorf("inherited authTokens = %v, want [shared]", inherits.AuthTokens)
	}
	if !inherits.LogEnabled.OrElse(false) {
		t.Error("inherited logEnabled = false, want true")
	}
	if got := inherits.ProbeInterval(); got != 5*time.Second {
		t.Errorf("inherited pingInterval = %v, want 5s", got)
	}

	overridesServer := config.Servers["overrides"]
	if overridesServer == nil || overridesServer.Options == nil {
		t.Fatal("mcpServers[overrides].options missing from loaded config")
	}
	overrides := overridesServer.Options
	if len(overrides.AuthTokens) != 1 || overrides.AuthTokens[0] != "own" {
		t.Errorf("overridden authTokens = %v, want [own]", overrides.AuthTokens)
	}
	if got := overrides.ProbeInterval(); got != time.Second {
		t.Errorf("overridden pingInterval = %v, want 1s", got)
	}

	// autoReconnect and reconnectInterval inherit like the other options, and
	// an explicit per-server value wins.
	if !inherits.AutoReconnect.Present() || !inherits.AutoReconnect.OrElse(false) {
		t.Error("inherited autoReconnect = false, want true")
	}
	if got := inherits.ReconnectDelay(); got != time.Second {
		t.Errorf("inherited reconnectInterval = %v, want 1s", got)
	}
	if overrides.AutoReconnect.OrElse(true) {
		t.Error("overridden autoReconnect = true, want false")
	}
	if got := overrides.ReconnectDelay(); got != 2*time.Second {
		t.Errorf("overridden reconnectInterval = %v, want 2s", got)
	}
}
