// Package proxy serves MCP routes and manages their downstream connections.
package proxy

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// readHeaderTimeout is how long a client may take to send request headers.
const readHeaderTimeout = 30 * time.Second

// A daemon publishes a route only after the downstream's first successful
// discovery. Routes can still appear after the readiness grace period.
type daemon struct {
	cfg     *config.Config
	baseURL *url.URL
	mux     *http.ServeMux

	started atomic.Bool
	mu      sync.RWMutex
	clients map[string]*downstream
}

// Serve runs the configured proxy until ctx is cancelled or a required
// downstream or the HTTP listener fails. It waits for cleanup before returning.
func Serve(ctx context.Context, cfg *config.Config) error {
	baseURL, err := url.Parse(cfg.Proxy.BaseURL)
	if err != nil {
		return redact.Error(err)
	}
	// Reserve the port before starting any downstream subprocesses.
	listener, err := net.Listen("tcp", cfg.Proxy.Addr)
	if err != nil {
		return fmt.Errorf("HTTP server failed: %w", err)
	}

	d := &daemon{
		cfg:     cfg,
		baseURL: baseURL,
		mux:     http.NewServeMux(),
		clients: make(map[string]*downstream, len(cfg.Servers)),
	}
	d.mux.HandleFunc("GET /_healthz", healthHandler(cfg, nil))
	d.mux.HandleFunc("GET /_readyz", healthHandler(cfg, d.readiness))
	srv := &http.Server{
		Addr:    cfg.Proxy.Addr,
		Handler: d.mux,
		// Bound headers only. Both MCP transports support long-lived streams.
		ReadHeaderTimeout: readHeaderTimeout,
	}

	startupCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	ready := d.startClients(startupCtx, cancel)
	serverDone := make(chan error, 1)
	go func() {
		slog.Info("Starting server", "type", cfg.Proxy.Type, "addr", cfg.Proxy.Addr)
		serverDone <- srv.Serve(listener)
	}()

	err = d.wait(startupCtx, ready, serverDone)
	if ctx.Err() != nil {
		slog.Info("Shutdown signal received")
	} else if cause := context.Cause(startupCtx); cause != nil {
		err = fmt.Errorf("failed to initialize clients: %w", cause)
	}
	cancel(nil)
	// A pending connect can still mount a route. Join every startup goroutine
	// before walking the map to close all transports and subprocesses.
	<-ready
	return errors.Join(err, d.shutdown(srv))
}

func (d *daemon) wait(ctx context.Context, ready <-chan struct{}, serverDone <-chan error) error {
	grace := d.cfg.Proxy.StartupGrace()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	for {
		select {
		case <-ready:
			ready = nil
			timer.Stop()
			if ctx.Err() == nil {
				d.started.Store(true)
				slog.Info("All clients initialized")
			}
		case <-timer.C:
			if d.started.CompareAndSwap(false, true) {
				slog.Warn("Reporting ready while clients are still connecting", "grace", grace)
			}
		case err := <-serverDone:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("HTTP server failed: %w", err)
			}
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

func (d *daemon) readiness() readinessReport {
	if !d.started.Load() {
		return readinessReport{}
	}
	d.mu.RLock()
	report := readinessReport{started: true, mounted: len(d.clients)}
	for name, c := range d.clients {
		if c.Health() == healthFailed {
			report.unhealthy = append(report.unhealthy, redact.ServerName(name))
		}
	}
	d.mu.RUnlock()
	slices.Sort(report.unhealthy)
	return report
}

func (d *daemon) shutdown(srv *http.Server) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var errs []error
	if err := srv.Shutdown(ctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		// SSE streams can outlast the grace period. Force them closed.
		slog.Warn("Graceful shutdown timed out, closing open connections", "err", err)
		if err := srv.Close(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs = append(errs, err)
		}
	}
	for name, c := range d.clients {
		slog.Info("Shutting down", "client", redact.ServerName(name))
		if err := c.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close client %q: %w", redact.ServerName(name), err))
		}
	}
	return errors.Join(errs...)
}
