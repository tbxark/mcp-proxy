package proxy

import (
	"context"
	"log/slog"
	"path"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// startClients connects enabled routes concurrently. A required failure
// cancels optional retry loops as well as the HTTP server.
func (d *daemon) startClients(ctx context.Context, cancel context.CancelCauseFunc) <-chan struct{} {
	var startup sync.WaitGroup
	for name, conf := range d.cfg.Servers {
		if !conf.Enabled() {
			slog.Info("Disabled", "client", redact.ServerName(name))
			continue
		}
		startup.Go(func() {
			if err := d.initialize(ctx, name, conf); err != nil {
				cancel(err)
			}
		})
	}
	done := make(chan struct{})
	go func() {
		startup.Wait()
		close(done)
	}()
	return done
}

func (d *daemon) initialize(ctx context.Context, name string, conf *config.Server) error {
	label := redact.ServerName(name)
	slog.Info("Connecting", "client", label)
	// Creating the route depends only on configuration. Do it once, before
	// newDownstream can start a stdio subprocess.
	r, err := newRoute(name, d.cfg.Proxy)
	if err != nil {
		return startupFailed(name, conf, err)
	}
	info := mcp.Implementation{Name: d.cfg.Proxy.Name, Version: d.cfg.Proxy.Version}
	interval := conf.Options.ReconnectDelay()
	for ctx.Err() == nil {
		c, err := newDownstream(name, conf)
		action := "Retrying client creation"
		if err == nil {
			err = c.addToMCPServer(ctx, info, r.mcpServer)
			if err == nil {
				d.mount(name, r, c)
				slog.Info("Connected", "client", label)
				return nil
			}
			_ = c.Close()
			action = "Retrying connection"
		}
		if ctx.Err() != nil {
			return nil
		}
		if !conf.Options.ShouldReconnect() || conf.Options.FailFast() {
			return startupFailed(name, conf, err)
		}
		if permanentStartupError(err) {
			slog.Error("Not retrying, downstream cannot connect without intervention", "client", label, "err", redact.Error(err))
			return nil
		}
		slog.Warn(action, "client", label, "err", redact.Error(err), "retryIn", interval)
		if !retryWait(ctx, interval) {
			return nil
		}
	}
	return nil
}

func (d *daemon) mount(name string, r *route, c *downstream) {
	label := redact.ServerName(name)
	opts := c.conf.Options
	// Recovery covers every middleware. The logger also sees rejected requests.
	middlewares := []middleware{recoverMiddleware(label), hostGuardMiddleware(d.baseURL.Hostname())}
	if opts.LogRequests() {
		middlewares = append(middlewares, loggerMiddleware(label))
	}
	if opts != nil && len(opts.AuthTokens) > 0 {
		middlewares = append(middlewares, newAuthMiddleware(opts.AuthTokens))
	}
	// Last, so host guard and auth run before it answers anything.
	if d.cfg.Proxy.Type == config.ProxyStreamableHTTP {
		r.mcpServer.GetHooks().AddAfterDiscover(c.advertiseSkills)
		middlewares = append(middlewares, skillsMiddleware(c))
	}
	// Keep escaped spaces and braces in the public prefix literal for ServeMux.
	pattern := path.Join("/", d.baseURL.EscapedPath(), config.ServerRoute(name)) + "/"
	slog.Info("Handling requests", "client", label)
	d.mux.Handle(pattern, chainMiddleware(r.handler, middlewares...))
	d.mu.Lock()
	d.clients[name] = c
	d.mu.Unlock()
}

// startupFailed reports a downstream that could not be started and will not be
// retried, so the rest of the proxy still serves. It is only for terminal
// failures: an attempt about to be retried logs its WARN retry line instead
// (an unreachable backend is not an error), and logging both would emit an
// ERROR for every retry of a backend that is simply not up yet.
//
// The error is redacted before it is logged or returned: it is propagated out
// of the startup loop and logged by main, and a transport error embeds
// the downstream URL, which may carry a credential in its query. The returned
// error is non-nil when panicIfInvalid makes the failure fatal for the whole
// process.
func startupFailed(name string, clientConfig *config.Server, err error) error {
	slog.Error("Failed to start client", "client", redact.ServerName(name), "err", redact.Error(err))
	if clientConfig.Options.FailFast() {
		return redact.Error(err)
	}
	return nil
}

// permanentStartupError reports whether retrying cannot help: a downstream that
// needs interactive OAuth authorization stays unconnectable until someone runs
// `mcp-proxy -authorize`, so autoReconnect must stop rather than retry it every
// interval forever and keep hitting the provider. The message already carries
// the authorize command (see oauthAwareError), so the single ERROR is actionable.
//
// Only this case is classified. A plain 401 from a static bearer-token server is
// a transport error indistinguishable from any other connection failure, and a
// missing stdio command is expected to appear later, so both still retry.
func permanentStartupError(err error) bool {
	return client.IsOAuthAuthorizationRequiredError(err)
}

// retryWait sleeps out one reconnect interval, reporting false if the context
// ended first (the proxy is shutting down).
func retryWait(ctx context.Context, interval time.Duration) bool {
	timer := time.NewTimer(interval)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
