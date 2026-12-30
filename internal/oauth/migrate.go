package oauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/tbxark/mcp-proxy/internal/config"
)

// Migrate copies the legacy credentials for an explicitly selected server.
// Publish the pair together and leave the originals and existing destination untouched.
func Migrate(cfg *config.Config, name string) error {
	server := cfg.Servers[name]
	if server == nil || server.OAuth == nil || server.OAuth.StorageScope() == "" {
		return errors.New("select an OAuth server from the loaded configuration")
	}
	old := storage{name: name}
	src, err := old.tokenPath()
	if err != nil {
		return err
	}
	token, err := newFileTokenStore(src).GetToken(context.Background())
	if err != nil {
		return fmt.Errorf("read legacy OAuth token: %w", err)
	}
	dst, err := storageFor(name, server.OAuth).tokenPath()
	if err != nil {
		return err
	}
	dir := filepath.Dir(dst)
	if _, err := os.Lstat(dir); err == nil {
		return errors.New("OAuth destination already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".migrate-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if server.OAuth.ClientID == "" {
		rc, ok, err := old.readRegisteredClient()
		if err != nil {
			return err
		}
		if !ok {
			return errors.New("missing legacy OAuth client registration, use -authorize")
		}
		if err := writePrivateJSON(filepath.Join(tmp, "client.json"), rc); err != nil {
			return err
		}
	}
	if err := writePrivateJSON(filepath.Join(tmp, "token.json"), token); err != nil {
		return err
	}
	return os.Rename(tmp, dir)
}
