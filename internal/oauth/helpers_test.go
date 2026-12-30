package oauth

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/mark3labs/mcp-go/client/transport"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func writeTestToken(t *testing.T, serverName string, token *transport.Token) {
	t.Helper()
	path, err := (storage{name: serverName}).tokenPath()
	if err != nil {
		t.Fatalf("tokenPath: %v", err)
	}
	store := newFileTokenStore(path)
	if err := store.SaveToken(context.Background(), token); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
}
