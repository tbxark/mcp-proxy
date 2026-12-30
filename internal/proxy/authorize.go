package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/mark3labs/mcp-go/client"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/oauth"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// Authorize connects to one downstream and completes interactive OAuth
// if either transport startup or initialization requires consent.
func Authorize(cfg *config.Config, serverName, version string) error {
	label := redact.ServerName(serverName)
	clientConfig, ok := cfg.Servers[serverName]
	if !ok {
		return fmt.Errorf("no server named %q in config", label)
	}
	if clientConfig.Command != "" {
		return fmt.Errorf("server %q is a stdio server, OAuth authorization does not apply", label)
	}
	oauthConf := clientConfig.OAuth
	if oauthConf == nil {
		return fmt.Errorf("server %q has no oauth config; add mcpServers.%s.oauth to config.json first", label, label)
	}
	credentials, err := oauth.NewForLogin(serverName, oauthConf)
	if err != nil {
		return err
	}
	c, err := openDownstream(serverName, clientConfig, credentials)
	if err != nil {
		return fmt.Errorf("failed to create client: %w", err)
	}
	defer func() { _ = c.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if err := c.startTransport(ctx, c.client); err != nil {
		if authErr := credentials.Authorize(ctx, err); authErr != nil {
			return authErr
		}
		if err := c.startTransport(ctx, c.client); err != nil {
			return fmt.Errorf("failed to start client after authorization: %w", redact.Error(err))
		}
	}

	if err := c.initializeCLI(ctx, "mcp-proxy-authorize", version); err != nil {
		if authErr := credentials.Authorize(ctx, err); authErr != nil {
			return authErr
		}
		if err := c.initializeCLI(ctx, "mcp-proxy-authorize", version); err != nil {
			return fmt.Errorf("failed to initialize after authorization: %w", redact.Error(err))
		}
	}

	slog.Info("Authorization successful; restart the daemon to mount the server route", "server", label)
	return nil
}

// oauthAwareError rewrites an OAuthAuthorizationRequiredError into a message
// that tells the operator exactly what to run, instead of a generic
// connection failure. The daemon never attempts the interactive flow itself.
func oauthAwareError(serverName string, err error) error {
	if client.IsOAuthAuthorizationRequiredError(err) {
		return fmt.Errorf("not authorized yet, run: mcp-proxy -authorize %s -config <path>: %w", serverName, err)
	}
	return err
}
