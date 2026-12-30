package oauth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/redact"
	"github.com/tbxark/mcp-proxy/internal/testutil"
)

func TestOAuthMigrationScopesAndPreservesCredentials(t *testing.T) {
	dir := testutil.UserConfigDir(t)
	const name = "notes/private-route"
	const input = `{
		"mcpProxy":{"baseURL":"http://localhost:9190","addr":":9190","name":"test","version":"1"},
		"mcpServers":{"notes/private-route":{"url":"https://example.com/mcp","oauth":{}}}}`
	read := func(file, data string) *config.Config {
		t.Helper()
		path := filepath.Join(dir, file)
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path, config.LoadOptions{ExpandEnv: true, HTTPTimeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	credentials := func(cfg *config.Config) *Credentials {
		t.Helper()
		server := cfg.Servers[name]
		if server == nil || server.OAuth == nil {
			t.Fatal("missing OAuth server after loading configuration")
		}
		return New(name, server.OAuth)
	}
	legacy := storage{name: name}
	writeTestToken(t, name, &transport.Token{AccessToken: "old", RefreshToken: "refresh"})
	cfg := read("one.json", input)
	if status, ok := credentials(cfg).Status(); ok || strings.Contains(status, "private-route") {
		t.Fatal("legacy credentials were used implicitly or the route was exposed")
	}
	if err := Migrate(cfg, name); err == nil {
		t.Fatal("migrated a token without its dynamic client")
	}
	if err := legacy.saveRegisteredClient(registeredClient{ClientID: "registered", ClientSecret: "secret", TokenEndpointAuthMethod: "client_secret_post"}); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(cfg, name); err != nil {
		t.Fatal(err)
	}
	reloaded := credentials(read("one.json", input))
	if _, ok := reloaded.Status(); !ok {
		t.Fatal("doctor did not find migrated token")
	}
	daemon, err := New(redact.ServerName(name), reloaded.conf).TransportConfig()
	if err != nil || daemon.ClientID != "registered" || daemon.TokenEndpointAuthMethod != "client_secret_post" {
		t.Fatalf("registration lost: %v", err)
	}
	token, err := daemon.TokenStore.GetToken(t.Context())
	if err != nil || token.AccessToken != "old" || token.RefreshToken != "refresh" {
		t.Fatalf("token lost: %v", err)
	}
	if err := daemon.TokenStore.SaveToken(t.Context(), &transport.Token{AccessToken: "new"}); err != nil {
		t.Fatal(err)
	}
	if err := Migrate(cfg, name); err == nil {
		t.Fatal("migration overwrote an existing destination")
	}
	oldPath, err := legacy.tokenPath()
	if err != nil {
		t.Fatal(err)
	}
	oldToken, err := newFileTokenStore(oldPath).GetToken(t.Context())
	if err != nil || oldToken.AccessToken != "old" {
		t.Fatalf("legacy file modified: %v", err)
	}
	for _, other := range []*config.Config{
		read("two.json", input),
		read("one.json", strings.Replace(input, "example.com", "example.org", 1)),
		read("one.json", strings.Replace(input, `"oauth":{}`, `"oauth":{"clientId":"other"}`, 1)),
		read("one.json", strings.Replace(input, `"oauth":{}`, `"oauth":{"authServerMetadataUrl":"https://example.org/meta"}`, 1)),
	} {
		if _, ok := credentials(other).Status(); ok {
			t.Fatal("credential crossed a storage boundary")
		}
	}
}
