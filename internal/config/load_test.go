package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Defaults: an omitted mcpProxy.type means streamable-http, and a url-only
// server means a streamable-http downstream.
func TestLoadDefaultsToStreamableHTTP(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.json")
	data := []byte(`{
		"mcpProxy": {
			"baseURL": "http://localhost:9090",
			"addr": ":9090",
			"name": "test",
			"version": "test"
		},
		"mcpServers": {
			"remote": {"url": "https://example.com/mcp"}
		}
	}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	config, err := Load(path, LoadOptions{HTTPTimeout: 10 * time.Second})
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	if config.Proxy.Type != ProxyStreamableHTTP {
		t.Errorf("mcpProxy.type = %q, want %q", config.Proxy.Type, ProxyStreamableHTTP)
	}
	parsed, err := config.Servers["remote"].ResolveTransport()
	if err != nil {
		t.Fatalf("parse remote server: %v", err)
	}
	if parsed.TransportType != TransportStreamableHTTP {
		t.Errorf("url-only server parsed as %q, want streamable-http", parsed.TransportType)
	}
}

func TestLoadRejectsInvalidServerConfig(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.json")
	data := []byte(`{
		"mcpProxy": {
			"baseURL": "http://localhost:9090",
			"addr": ":9090",
			"name": "test",
			"version": "test",
			"type": "streamable-http"
		},
		"mcpServers": {
			"broken": {"transportType": "streamable-http"}
		}
	}`)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	_, err := Load(path, LoadOptions{HTTPTimeout: 10 * time.Second})
	if err == nil || !strings.Contains(err.Error(), `mcpServers["broken"]`) {
		t.Fatalf("load error = %v, want broken server context", err)
	}
}
