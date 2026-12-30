// Package oauth manages downstream OAuth credentials and interactive authorization.
package oauth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// Credentials shares the same registration and token storage across
// reconnects. A login that replaces a stale registration has its own state.
type Credentials struct {
	conf      *config.OAuth
	storage   storage
	replacing bool
}

// New selects the credentials used by the daemon and diagnostics.
func New(name string, conf *config.OAuth) *Credentials {
	return &Credentials{conf: conf, storage: storageFor(name, conf)}
}

// NewForLogin ignores both the client and token when the saved registration
// belongs to a different redirect URI. A configured client ID is always used.
func NewForLogin(name string, conf *config.OAuth) (*Credentials, error) {
	c := New(name, conf)
	if conf.ClientID == "" {
		saved, ok, err := c.storage.readRegisteredClient()
		if err != nil {
			return nil, err
		}
		c.replacing = ok && saved.RedirectURI != conf.RedirectURL()
	}
	return c, nil
}

// TransportConfig restores the dynamic client ID and secret as well as the
// token store. The SDK needs both to refresh a token after a restart.
func (c *Credentials) TransportConfig() (transport.OAuthConfig, error) {
	conf := c.conf
	tokenPath, err := c.storage.tokenPath()
	if err != nil {
		return transport.OAuthConfig{}, err
	}
	store := newFileTokenStore(tokenPath)
	store.ignoreExisting = c.replacing
	clientID, clientSecret := conf.ClientID, conf.ClientSecret
	var authMethod, credentialsIssuer string
	if clientID == "" && !c.replacing {
		saved, ok, rErr := c.storage.readRegisteredClient()
		if rErr != nil {
			return transport.OAuthConfig{}, rErr
		}
		if ok {
			clientID, clientSecret = saved.ClientID, saved.ClientSecret
			authMethod = saved.TokenEndpointAuthMethod
			credentialsIssuer = saved.Issuer
		}
	}
	return transport.OAuthConfig{
		ClientID:                clientID,
		ClientSecret:            clientSecret,
		RedirectURI:             conf.RedirectURL(),
		Scopes:                  conf.Scopes,
		TokenStore:              store,
		TokenEndpointAuthMethod: authMethod,
		CredentialsIssuer:       credentialsIssuer,
		PKCEEnabled:             !conf.PKCEDisabled,
		AuthServerMetadataURL:   conf.AuthServerMetadataURL,
	}, nil
}

// Status checks the local token without initiating a refresh.
func (c *Credentials) Status() (string, bool) {
	name := redact.ServerName(c.storage.name)
	path, err := c.storage.tokenPath()
	if err != nil {
		return fmt.Sprintf("error: %v", err), false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	token, err := newFileTokenStore(path).GetToken(ctx)
	if errors.Is(err, transport.ErrNoToken) {
		return fmt.Sprintf("NOT AUTHORIZED (no token on file; run: mcp-proxy -authorize %s -config <path>)", name), false
	}
	if err != nil {
		return fmt.Sprintf("error reading token: %v", err), false
	}

	// An empty access token cannot authenticate even if it has no expiry.
	hasRefresh := token.RefreshToken != ""
	switch {
	case token.AccessToken == "":
		if hasRefresh {
			return "MISSING ACCESS TOKEN (no access token; has refresh token, daemon restart or -doctor may refresh it)", false
		}
		return fmt.Sprintf("MISSING ACCESS TOKEN (no access token; re-run: mcp-proxy -authorize %s -config <path>)", name), false
	case token.IsExpired():
		age := time.Since(token.ExpiresAt).Round(time.Minute)
		if hasRefresh {
			return fmt.Sprintf("EXPIRED %s ago (has refresh token; daemon restart or -doctor may refresh it)", age), false
		}
		return fmt.Sprintf("EXPIRED %s ago (no refresh token; re-run: mcp-proxy -authorize %s -config <path>)", age, name), false
	case token.ExpiresAt.IsZero():
		return "ok (token does not expire)", true
	default:
		return fmt.Sprintf("ok (expires in %s)", time.Until(token.ExpiresAt).Round(time.Minute)), true
	}
}
