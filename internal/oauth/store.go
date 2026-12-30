package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/tbxark/mcp-proxy/internal/config"
)

// fileTokenStore persists a single OAuth token to a JSON file, so tokens
// survive proxy restarts and can be shared between a one-off `-authorize`
// run and the long-running daemon.
type fileTokenStore struct {
	path string
	mu   sync.Mutex
	// During replacement registration the old token belongs to the old client.
	ignoreExisting bool
}

func newFileTokenStore(path string) *fileTokenStore {
	return &fileTokenStore{path: path}
}

func legacyName(serverName string) (string, error) {
	if serverName == "" {
		return "", errors.New("OAuth server name cannot be empty")
	}
	if serverName != "." && serverName != ".." && len(serverName) <= 128 {
		safe := true
		for _, r := range serverName {
			if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '.' && r != '_' && r != '-' {
				safe = false
				break
			}
		}
		if safe {
			return serverName, nil
		}
	}
	sum := sha256.Sum256([]byte(serverName))
	return fmt.Sprintf("server-%x", sum[:12]), nil
}

// Loaded configs always have a scope. Only explicit migration reads the
// original flat, name-only store.
type storage struct {
	name, scope string
}

func storageFor(name string, conf *config.OAuth) storage {
	return storage{name: name, scope: conf.StorageScope()}
}

func (s storage) tokenPath() (string, error) {
	return s.path("token.json", ".json")
}

func (s storage) clientPath() (string, error) {
	return s.path("client.json", "@client.json")
}

func (s storage) path(file, legacySuffix string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("failed to determine user config dir: %w", err)
	}
	root := filepath.Join(dir, "mcp-proxy", "oauth")
	if s.scope != "" {
		return filepath.Join(root, "v2", s.scope, file), nil
	}
	name, err := legacyName(s.name)
	if err != nil {
		return "", err
	}
	return filepath.Join(root, name+legacySuffix), nil
}

func (s *fileTokenStore) GetToken(ctx context.Context) (*transport.Token, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ignoreExisting {
		return nil, transport.ErrNoToken
	}
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, transport.ErrNoToken
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read token file %s: %w", s.path, err)
	}
	var token transport.Token
	if err := json.Unmarshal(data, &token); err != nil {
		return nil, fmt.Errorf("failed to parse token file %s: %w", s.path, err)
	}
	// A token file with no access token and no refresh token is not a usable
	// credential.
	if token.AccessToken == "" && token.RefreshToken == "" {
		return nil, transport.ErrNoToken
	}
	return &token, nil
}

func (s *fileTokenStore) SaveToken(ctx context.Context, token *transport.Token) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if token == nil {
		return errors.New("cannot save a nil OAuth token")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := writePrivateJSON(s.path, token); err != nil {
		return err
	}
	s.ignoreExisting = false
	return nil
}

func writePrivateJSON(path string, value any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("failed to create OAuth storage directory: %w", err)
	}
	if err := os.Chmod(dir, 0700); err != nil {
		return fmt.Errorf("failed to secure OAuth storage directory: %w", err)
	}
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal OAuth data: %w", err)
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create temporary OAuth file: %w", err)
	}
	tmpPath := tmp.Name()
	closed := false
	defer func() {
		if !closed {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpPath)
	}()
	if err := tmp.Chmod(0600); err != nil {
		return fmt.Errorf("failed to secure temporary OAuth file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("failed to write temporary OAuth file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("failed to sync temporary OAuth file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to close temporary OAuth file: %w", err)
	}
	closed = true
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("failed to replace OAuth file %s: %w", path, err)
	}
	return nil
}

// registeredClient is what clientPath persists: the client_id (and
// client_secret, if the provider issued one) obtained via RFC 7591 dynamic
// client registration during a `-authorize` run. RegisterClient only
// mutates the in-memory OAuthHandler of that one-off process, so without
// persisting it here, a freshly-started daemon would build a new
// OAuthHandler with an empty ClientID and every subsequent token refresh
// would silently send client_id="" and be rejected by the provider.
type registeredClient struct {
	Issuer       string `json:"issuer,omitempty"`
	ClientID     string `json:"clientId"`
	ClientSecret string `json:"clientSecret,omitempty"`
	// RedirectURI is the redirect URI the client was registered with. Files
	// written before it was recorded have none.
	RedirectURI             string `json:"redirectUri,omitempty"`
	TokenEndpointAuthMethod string `json:"tokenEndpointAuthMethod,omitempty"`
}

// readRegisteredClient returns the whole persisted registration, including
// the redirect URI it was made with.
func (s storage) readRegisteredClient() (registeredClient, bool, error) {
	path, err := s.clientPath()
	if err != nil {
		return registeredClient{}, false, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return registeredClient{}, false, nil
	}
	if err != nil {
		return registeredClient{}, false, fmt.Errorf("failed to read client file %s: %w", path, err)
	}
	return parseRegisteredClient(path, data)
}

func parseRegisteredClient(path string, data []byte) (registeredClient, bool, error) {
	var rc registeredClient
	if err := json.Unmarshal(data, &rc); err != nil {
		return registeredClient{}, false, fmt.Errorf("failed to parse client file %s: %w", path, err)
	}
	if rc.ClientID == "" {
		return registeredClient{}, false, fmt.Errorf("client file %s does not contain a clientId", path)
	}
	return rc, true, nil
}

// saveRegisteredClient persists a dynamically-registered client's
// credentials so future daemon starts (and re-authorizations) reuse the
// same registration instead of getting an empty ClientID. redirectURI is the
// one it was registered with, so a later -authorize can tell when the config
// has moved on from it.
func (s storage) saveRegisteredClient(rc registeredClient) error {
	path, err := s.clientPath()
	if err != nil {
		return err
	}
	if rc.ClientID == "" {
		return errors.New("cannot save an empty OAuth clientId")
	}
	return writePrivateJSON(path, rc)
}
