package proxy

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/oauth"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// A downstream owns one route's active connection, catalog and background work.
type downstream struct {
	name        string
	conf        config.Server
	credentials *oauth.Credentials
	health      atomic.Int32

	// mu protects the live transport and lifetime cancellation. Requests
	// hold it only long enough to take a snapshot of the current transport.
	mu       sync.RWMutex
	client   *client.Client
	stopLife context.CancelFunc
	closed   atomic.Bool

	// connectMu serializes initial discovery, reconnects and catalog refreshes.
	connectMu        sync.Mutex
	stopSubscription context.CancelFunc
	hasConnected     bool

	// Set when attaching the route. Reconnects use its lifetime, never the
	// individual HTTP request that noticed a lost session.
	lifeCtx    context.Context
	clientInfo mcp.Implementation
	mcpServer  *server.MCPServer
	pingDone   chan struct{}

	// The same route filter governs the registered catalog and live skills.
	resourceFilter func(...string) bool

	// blockedURIs holds the normalized URIs a block-mode resourceFilter hides,
	// checked again on every read (see resourceReadAllowed). nil means no
	// block-mode filter. Rebuilt on every catalog registration.
	blockedMu   sync.RWMutex
	blockedURIs map[string]struct{}

	// hadSession holds the transports (*client.Client) that the downstream gave
	// a streamable-http session on initialize. It is keyed by transport, not
	// kept for the live one only, because requests still in flight on a
	// replaced transport must be recognized too. See sessionLost.
	hadSession sync.Map

	// One queued refresh per transport and catalog section. connectMu
	// serializes these with catalog discovery during reconnects.
	pendingRefresh sync.Map

	// retired holds replaced streamable-http transports until retireGrace has
	// passed; see retire.
	retiredMu sync.Mutex
	retired   map[*client.Client]*time.Timer
}

// errClientClosed is returned by connect once Close has run. It is terminal:
// nothing retries a closed client.
var errClientClosed = errors.New("client is closed")

func newDownstream(name string, conf *config.Server) (*downstream, error) {
	return openDownstream(name, conf, nil)
}

func openDownstream(name string, conf *config.Server, credentials *oauth.Credentials) (*downstream, error) {
	resolved, err := conf.ResolveTransport()
	if err != nil {
		return nil, err
	}
	if credentials == nil && resolved.OAuth != nil {
		credentials = oauth.New(name, resolved.OAuth)
	}
	c := &downstream{
		name:        redact.ServerName(name),
		conf:        resolved,
		credentials: credentials,
	}
	// The first transport is built here: for stdio that spawns the subprocess,
	// so a missing command fails at startup rather than on first use.
	// Block listed URIs from the start, so a read through a template is refused
	// even if listing the downstream's resources fails.
	c.resourceFilter = resourceFilterFunc(c.name, c.conf.Options)
	c.setBlockedURIs(nil)
	raw, err := c.buildRawClient()
	if err != nil {
		return nil, err
	}
	c.client = raw
	return c, nil
}

// addToMCPServer attaches the downstream once and starts its keepalive loop.
// Either cancelling the daemon context or closing this client ends the loop.
func (c *downstream) addToMCPServer(ctx context.Context, clientInfo mcp.Implementation, mcpServer *server.MCPServer) error {
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return errClientClosed
	}
	c.lifeCtx, c.stopLife = context.WithCancel(ctx)
	c.mu.Unlock()
	c.clientInfo = clientInfo
	c.mcpServer = mcpServer
	if err := c.connect(c.lifeCtx, nil); err != nil {
		c.stopLife()
		return err
	}
	c.pingDone = make(chan struct{})
	go func() {
		defer close(c.pingDone)
		c.startPingTask(c.lifeCtx)
	}()
	return nil
}

// getClient returns the live transport, or nil before the first connection.
// Forwarded calls and the health probe go through it, so reconnecting can swap
// the transport underneath them.
func (c *downstream) getClient() *client.Client {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.client
}

// connect initializes a transport and discovers tools before publishing it.
// Prompt and resource listings are optional and run after the swap. Handlers
// resolve the live transport via getClient on each request.
func (c *downstream) connect(ctx context.Context, previous *client.Client) error {
	c.connectMu.Lock()
	defer c.connectMu.Unlock()

	if c.closed.Load() {
		return errClientClosed
	}

	// Reuse the transport built at construction for the very first attempt;
	// after that (or after a failed first attempt, which nils it out) build a
	// fresh one so a dead transport is never reused.
	raw := c.getClient()
	// A request and a probe can observe the same failed transport. After
	// waiting for the lock, reuse any connection another caller installed.
	if previous != nil && raw != previous {
		return nil
	}
	if raw == nil || c.hasConnected {
		var err error
		raw, err = c.buildRawClient()
		if err != nil {
			return err
		}
	}

	c.watchNotifications(raw)

	connected := false
	// Until the swap below succeeds, this transport is not owned by the client
	// and must be closed on the way out.
	defer func() {
		if !connected {
			c.forget(raw)
			_ = raw.Close()
		}
	}()

	raw, initResult, err := c.handshake(ctx, raw)
	if err != nil {
		return oauthAwareError(c.name, err)
	}
	stopSubscription := c.subscribeCatalog(raw, initResult.Capabilities)
	defer func() {
		if !connected && stopSubscription != nil {
			stopSubscription()
		}
	}()

	// Finish the mandatory discovery before replacing a working transport.
	// Failure leaves the old connection and catalog in place for the next retry.
	catalogCtx, cancelCatalog := context.WithTimeout(ctx, catalogTimeout)
	defer cancelCatalog()
	if err := c.registerCatalogSafely(func() error {
		return c.addToolsToServer(catalogCtx, raw, c.mcpServer)
	}); err != nil {
		return err
	}
	// First connect only: later, server.WithInstructions races handleInitialize.
	if !c.hasConnected {
		forwardInstructions(c.mcpServer, initResult)
	}

	if err := c.publish(raw, stopSubscription); err != nil {
		return err
	}
	connected = true
	slog.Info("Successfully initialized MCP client", "client", c.name)

	// Optional sections fail independently. Preserve a previously published
	// section on transient failure, and clear it when no longer supported.
	for _, add := range []func(context.Context, *server.MCPServer) error{
		c.addPromptsToServer, c.addResourcesToServer, c.addResourceTemplatesToServer,
	} {
		if err := c.registerCatalogSafely(func() error { return add(catalogCtx, c.mcpServer) }); err != nil {
			slog.Warn("Failed to load optional catalog section", "client", c.name, "err", redact.Error(err))
		}
	}

	c.health.Store(int32(healthOK))
	return nil
}

// publish transfers ownership of the connection to the route. It runs
// under connectMu, with mu guarding the swap against Close and live reads.
func (c *downstream) publish(raw *client.Client, stopSubscription context.CancelFunc) error {
	c.mu.Lock()
	if c.closed.Load() {
		c.mu.Unlock()
		return errClientClosed
	}
	if streamableSessionID(raw) != "" {
		c.hadSession.Store(raw, struct{}{})
	}
	old := c.client
	c.client = raw
	c.mu.Unlock()

	if c.stopSubscription != nil {
		c.stopSubscription()
	}
	c.stopSubscription = stopSubscription
	c.hasConnected = true
	if old != nil && old != raw {
		c.retire(old)
	}
	return nil
}

// forget drops a transport that failed to establish, so the next attempt
// builds a new one instead of reusing a broken one.
func (c *downstream) forget(raw *client.Client) {
	c.mu.Lock()
	if c.client == raw {
		c.client = nil
	}
	c.mu.Unlock()
}

// forwardInstructions passes the backend's initialize instructions through to the
// proxy's own server. Without it the proxy answers initialize with no instructions,
// so clients never see the guidance the backend server provides.
func forwardInstructions(mcpServer *server.MCPServer, res *mcp.InitializeResult) {
	if mcpServer == nil || res == nil || res.Instructions == "" {
		return
	}
	server.WithInstructions(res.Instructions)(mcpServer)
}

func (c *downstream) Close() error {
	c.mu.Lock()
	if c.closed.Swap(true) {
		c.mu.Unlock()
		return nil
	}
	stop, cl := c.stopLife, c.client
	c.mu.Unlock()
	if stop != nil {
		stop()
	}
	c.closeRetired()
	if cl == nil {
		return nil
	}
	err := cl.Close()
	// A stdio subprocess that already died, or that exits non-zero when its
	// stdin is closed (many MCP servers do), is not a failure to close it.
	// Reporting it as one would make the proxy exit non-zero after an
	// otherwise clean shutdown.
	if _, ok := errors.AsType[*exec.ExitError](err); ok {
		slog.Warn("Downstream server exited with an error", "client", c.name, "err", err)
		return nil
	}
	return err
}
