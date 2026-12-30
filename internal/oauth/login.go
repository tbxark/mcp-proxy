package oauth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// Authorize handles an OAuth challenge and returns other transport
// errors with any credentials in the downstream URL redacted.
func (c *Credentials) Authorize(ctx context.Context, err error) error {
	conf := c.conf
	if !client.IsOAuthAuthorizationRequiredError(err) {
		return redact.Error(err)
	}
	oauthHandler := client.GetOAuthHandler(err)

	redirectURI := conf.RedirectURL()
	callbackPath, addr, pErr := config.ParseRedirectURI(redirectURI, conf.CallbackListen != "")
	if pErr != nil {
		return pErr
	}
	if conf.CallbackListen != "" {
		if addr, pErr = config.ParseCallbackListen(conf.CallbackListen); pErr != nil {
			return pErr
		}
	}

	codeVerifier, err := client.GenerateCodeVerifier()
	if err != nil {
		return fmt.Errorf("failed to generate PKCE code verifier: %w", err)
	}
	codeChallenge := client.GenerateCodeChallenge(codeVerifier)

	state, err := client.GenerateState()
	if err != nil {
		return fmt.Errorf("failed to generate state: %w", err)
	}

	callbackChan := make(chan url.Values, 1)
	srv, err := startCallbackServer(addr, callbackPath, state, callbackChan)
	if err != nil {
		return fmt.Errorf("failed to start OAuth callback server: %w", err)
	}
	// A denied or malformed response can finish immediately. Let the
	// browser receive the complete reply before the CLI exits.
	defer func() {
		drain, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if srv.Shutdown(drain) != nil {
			_ = srv.Close()
		}
	}()

	saveOnApproval, err := c.ensureRegisteredClient(ctx, oauthHandler)
	if err != nil {
		return err
	}

	authURL, err := oauthHandler.GetAuthorizationURL(ctx, state, codeChallenge)
	if err != nil {
		return fmt.Errorf("failed to build authorization URL: %w", err)
	}

	fmt.Println("Open this URL to authorize:", authURL)
	openBrowser(authURL)

	slog.Info("Waiting for authorization callback", "server", redact.ServerName(c.storage.name), "redirect_uri", redirectURI, "listen", srv.Addr)
	select {
	case params := <-callbackChan:
		// Keep the full query. The SDK checks the issuer declared during
		// discovery and rejects repeated parameters before exchanging a code.
		if err := oauthHandler.ProcessAuthorizationCallback(ctx, params, codeVerifier); err != nil {
			if errors.Is(err, transport.ErrIssuerMismatch) {
				return transport.ErrIssuerMismatch
			}
			return fmt.Errorf("OAuth authorization failed: %w", err)
		}
		// A client that replaces a saved one is saved only once its token
		// has been issued: until then the saved client and its token stay
		// as they were, for the daemon to keep using, and a failed exchange
		// cannot leave the old token paired with the new client.
		if saveOnApproval {
			if err := c.storage.saveRegisteredClient(registrationFromHandler(oauthHandler, redirectURI)); err != nil {
				return fmt.Errorf("failed to persist registered OAuth client: %w", err)
			}
			c.replacing = false
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("timed out waiting for authorization callback: %w", ctx.Err())
	}
}

func registrationFromHandler(handler *transport.OAuthHandler, redirectURI string) registeredClient {
	return registeredClient{
		ClientID:                handler.GetClientID(),
		ClientSecret:            handler.GetClientSecret(),
		RedirectURI:             redirectURI,
		TokenEndpointAuthMethod: handler.GetTokenEndpointAuthMethod(),
		Issuer:                  handler.GetCredentialsIssuer(),
	}
}

// ensureRegisteredClient registers a dynamic client when the handler has no
// client ID. A first registration is saved at once. One that replaces a saved
// client is not: saveOnApproval tells the caller to save it once the sign-in
// has been approved and its token issued.
func (c *Credentials) ensureRegisteredClient(ctx context.Context, oauthHandler *transport.OAuthHandler) (saveOnApproval bool, err error) {
	redirectURI := c.conf.RedirectURL()
	if oauthHandler.GetClientID() != "" {
		return false, nil
	}
	if c.replacing {
		slog.Info("Registering a new OAuth client: the saved one was not registered for this redirect URI",
			"server", redact.ServerName(c.storage.name), "redirect_uri", redirectURI)
	}
	if err := oauthHandler.RegisterClient(ctx, "mcp-proxy ("+redact.ServerName(c.storage.name)+")"); err != nil {
		return false, fmt.Errorf("failed to register OAuth client: %w", err)
	}
	if c.replacing {
		return true, nil
	}
	if err := c.storage.saveRegisteredClient(registrationFromHandler(oauthHandler, redirectURI)); err != nil {
		return false, fmt.Errorf("failed to persist registered OAuth client: %w", err)
	}
	return false, nil
}
