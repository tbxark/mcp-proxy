package oauth

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/testutil"
)

func TestOAuthStorageName(t *testing.T) {
	t.Parallel()

	name, err := legacyName("notion-prod_1")
	if err != nil {
		t.Fatalf("safe storage name: %v", err)
	}
	if name != "notion-prod_1" {
		t.Fatalf("safe name = %q", name)
	}

	unsafeName, err := legacyName("../../credentials")
	if err != nil {
		t.Fatalf("unsafe storage name: %v", err)
	}
	if !strings.HasPrefix(unsafeName, "server-") || strings.ContainsAny(unsafeName, `/\\`) {
		t.Fatalf("unsafe name was not safely hashed: %q", unsafeName)
	}
	repeated, err := legacyName("../../credentials")
	if err != nil || repeated != unsafeName {
		t.Fatalf("storage name is not deterministic: %q, %q, %v", unsafeName, repeated, err)
	}

	if _, err := legacyName(""); err == nil {
		t.Fatal("empty server name was accepted")
	}
}

func TestFileTokenStoreSaveAndGet(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "nested", "token.json")
	store := newFileTokenStore(path)
	ctx := context.Background()

	if _, err := store.GetToken(ctx); !errors.Is(err, transport.ErrNoToken) {
		t.Fatalf("missing token error = %v, want ErrNoToken", err)
	}
	if err := store.SaveToken(ctx, nil); err == nil {
		t.Fatal("saving nil token succeeded")
	}

	first := &transport.Token{AccessToken: "first", TokenType: "Bearer", RefreshToken: "refresh-1"}
	if err := store.SaveToken(ctx, first); err != nil {
		t.Fatalf("save first token: %v", err)
	}
	second := &transport.Token{AccessToken: "second", TokenType: "Bearer", RefreshToken: "refresh-2"}
	if err := store.SaveToken(ctx, second); err != nil {
		t.Fatalf("replace token: %v", err)
	}

	got, err := store.GetToken(ctx)
	if err != nil {
		t.Fatalf("get token: %v", err)
	}
	if got.AccessToken != second.AccessToken || got.RefreshToken != second.RefreshToken {
		t.Fatalf("token = %#v, want %#v", got, second)
	}

	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat token: %v", err)
		}
		if permission := info.Mode().Perm(); permission != 0600 {
			t.Fatalf("token permissions = %o, want 600", permission)
		}
		dirInfo, err := os.Stat(filepath.Dir(path))
		if err != nil {
			t.Fatalf("stat token directory: %v", err)
		}
		if permission := dirInfo.Mode().Perm(); permission != 0700 {
			t.Fatalf("token directory permissions = %o, want 700", permission)
		}
	}

	temporaryFiles, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".token.json.tmp-*"))
	if err != nil {
		t.Fatalf("glob temporary files: %v", err)
	}
	if len(temporaryFiles) != 0 {
		t.Fatalf("temporary files were not cleaned up: %v", temporaryFiles)
	}
}

func TestFileTokenStoreHonorsCanceledContext(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	store := newFileTokenStore(filepath.Join(t.TempDir(), "token.json"))

	if _, err := store.GetToken(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetToken error = %v, want context.Canceled", err)
	}
	if err := store.SaveToken(ctx, &transport.Token{AccessToken: "token"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("SaveToken error = %v, want context.Canceled", err)
	}
}

func TestOAuthNonRefreshableTokenValidUntilExpiry(t *testing.T) {
	testutil.UserConfigDir(t)
	cfg, err := New("test", &config.OAuth{ClientID: "test"}).TransportConfig()
	if err != nil {
		t.Fatal(err)
	}
	writeTestToken(t, "test", &transport.Token{AccessToken: "valid", ExpiresAt: time.Now().Add(30 * time.Second)})
	header, err := transport.NewOAuthHandler(cfg).GetAuthorizationHeader(t.Context())
	if err != nil || header != "Bearer valid" {
		t.Fatalf("non-refreshable access token rejected before expiry: %q, %v", header, err)
	}
}

func TestOAuthTokenAndClientPathsDoNotAlias(t *testing.T) {
	testutil.UserConfigDir(t)
	const serverName = "notion"
	const collidingName = serverName + ".client"

	tokenPath, err := (storage{name: collidingName}).tokenPath()
	if err != nil {
		t.Fatalf("tokenPath: %v", err)
	}
	clientPath, err := (storage{name: serverName}).clientPath()
	if err != nil {
		t.Fatalf("clientPath: %v", err)
	}
	if tokenPath == clientPath {
		t.Fatalf("token path of %q aliases the client path of %q: %s", collidingName, serverName, tokenPath)
	}

	// Distinct servers never share a file, in either direction.
	for _, name := range []string{serverName, collidingName, "a.b", "server-abc"} {
		path, err := (storage{name: name}).tokenPath()
		if err != nil {
			t.Fatalf("tokenPath(%q): %v", name, err)
		}
		client, err := (storage{name: name}).clientPath()
		if err != nil {
			t.Fatalf("clientPath(%q): %v", name, err)
		}
		if path == client {
			t.Errorf("token and client paths alias for %q: %s", name, path)
		}
	}

	// Round trip: each schema is written and read back intact, so neither write
	// clobbered the other's file.
	if err := (storage{name: serverName}).saveRegisteredClient(registeredClient{ClientID: "cid-1", ClientSecret: "sec-1", RedirectURI: config.DefaultOAuthRedirectURI}); err != nil {
		t.Fatalf("saveRegisteredClient: %v", err)
	}
	if err := newFileTokenStore(tokenPath).SaveToken(context.Background(), &transport.Token{AccessToken: "tok", RefreshToken: "r"}); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	rc, ok, err := (storage{name: serverName}).readRegisteredClient()
	if err != nil || !ok || rc.ClientID != "cid-1" || rc.ClientSecret != "sec-1" {
		t.Fatalf("registered client after token write = (%q,%q,%v,%v), want (cid-1,sec-1,true,nil)", rc.ClientID, rc.ClientSecret, ok, err)
	}
	token, err := newFileTokenStore(tokenPath).GetToken(context.Background())
	if err != nil || token.AccessToken != "tok" {
		t.Fatalf("token after client write = (%v,%v), want token tok", token, err)
	}
}

// A file that holds no access token and no refresh token is not a usable
// credential, so it reads as "no token" and the daemon asks for authorization.
func TestGetTokenRejectsNonTokenFile(t *testing.T) {
	testutil.UserConfigDir(t)
	const serverName = "reviewfix-owner"

	path, err := (storage{name: serverName}).tokenPath()
	if err != nil {
		t.Fatalf("tokenPath: %v", err)
	}
	writeFile(t, path, `{"clientId":"x"}`)

	if _, err := newFileTokenStore(path).GetToken(context.Background()); !errors.Is(err, transport.ErrNoToken) {
		t.Fatalf("GetToken on a non-token file = %v, want ErrNoToken", err)
	}
}

func TestReplacementRegistrationIgnoresOldToken(t *testing.T) {
	testutil.UserConfigDir(t)
	writeTestToken(t, "remote", &transport.Token{AccessToken: "previous"})
	credentials := New("remote", &config.OAuth{})
	credentials.replacing = true
	conf, err := credentials.TransportConfig()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conf.TokenStore.GetToken(t.Context()); !errors.Is(err, transport.ErrNoToken) {
		t.Fatalf("replacement must start without the previous token, got %v", err)
	}
	daemon, err := New("remote", &config.OAuth{}).TransportConfig()
	if err != nil {
		t.Fatal(err)
	}
	if token, err := daemon.TokenStore.GetToken(t.Context()); err != nil || token.AccessToken != "previous" {
		t.Fatalf("daemon lost previous token before approval: %v", err)
	}
	if err := conf.TokenStore.SaveToken(t.Context(), &transport.Token{AccessToken: "new"}); err != nil {
		t.Fatal(err)
	}
	if token, err := conf.TokenStore.GetToken(t.Context()); err != nil || token.AccessToken != "new" {
		t.Fatalf("replacement could not read its issued token: %v", err)
	}
}
