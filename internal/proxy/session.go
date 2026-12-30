package proxy

import (
	"errors"
	"log/slog"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"

	"github.com/tbxark/mcp-proxy/internal/redact"
)

// streamableSessionID returns the session id the downstream gave raw on
// initialize, or "" when raw is not streamable-http or the server is stateless.
func streamableSessionID(raw *client.Client) string {
	if raw == nil {
		return ""
	}
	if t, ok := raw.GetTransport().(*transport.StreamableHTTP); ok {
		return t.GetSessionId()
	}
	return ""
}

// mcp-go returns ErrSessionTerminated for the rejected request and
// for later sends on the ended session. A concurrent 404 can also clear
// the ID while an unrelated call is running, so the ID alone never proves
// that a tool was rejected before execution. Stateless 404s are not sessions.
func (c *downstream) sessionLost(raw *client.Client, err error) bool {
	if raw == nil || !errors.Is(err, transport.ErrSessionTerminated) {
		return false
	}
	_, had := c.hadSession.Load(raw)
	return had
}

// retireGrace is how long a replaced streamable-http transport stays open.
const retireGrace = 10 * time.Second

// retire closes a transport that connect has just replaced. stdio and sse ones
// close at once, as before. A streamable-http one is closed after retireGrace:
// closing it at once cancels the requests still in flight on it, and a
// "context canceled" from our own Close cannot be told apart from a request the
// server may have run, so forward could not retry it. Those requests were sent
// on the session the downstream had just dropped, so the server refuses them
// within milliseconds; left to finish, they come back with that refusal, which
// sessionLost recognizes and forward retries on the new transport. A streamable
// HTTP transport owns no process, so keeping it open a few more seconds costs
// nothing but a few idle sockets.
func (c *downstream) retire(old *client.Client) {
	if _, ok := old.GetTransport().(*transport.StreamableHTTP); !ok {
		_ = old.Close()
		return
	}
	c.retiredMu.Lock()
	if c.closed.Load() {
		c.retiredMu.Unlock()
		c.hadSession.Delete(old)
		_ = old.Close()
		return
	}
	defer c.retiredMu.Unlock()
	if c.retired == nil {
		c.retired = map[*client.Client]*time.Timer{}
	}
	c.retired[old] = time.AfterFunc(retireGrace, func() {
		c.retiredMu.Lock()
		_, pending := c.retired[old]
		delete(c.retired, old)
		c.retiredMu.Unlock()
		if !pending {
			return // Close got to it first.
		}
		c.hadSession.Delete(old)
		_ = old.Close()
	})
}

// closeRetired closes every transport still waiting out retireGrace, so
// shutdown does not leave them open.
func (c *downstream) closeRetired() {
	c.retiredMu.Lock()
	pending := c.retired
	c.retired = nil
	c.retiredMu.Unlock()
	for old, timer := range pending {
		timer.Stop()
		c.hadSession.Delete(old)
		_ = old.Close()
	}
}

// recoverSession rebuilds the downstream after a forwarded request found its
// session lost, and returns the live client to retry the request on once, or
// nil when the request must fail as it is. It only acts with autoReconnect: the
// option is the opt-in contract for in-place recovery, and without it an
// orchestrator restarting the proxy owns recovery (the probe still reports the
// client unhealthy).
func (c *downstream) recoverSession(raw *client.Client, err error) *client.Client {
	if !c.sessionLost(raw, err) {
		return nil
	}
	c.markHealth(raw, healthFailed)
	if !c.conf.Options.ShouldReconnect() {
		return nil
	}
	ctx := c.lifeCtx
	if ctx == nil {
		return nil
	}
	slog.Warn("Downstream lost its session (restarted?), reconnecting", "client", c.name, "err", redact.Error(err))
	if rErr := c.connect(ctx, raw); rErr != nil {
		slog.Warn("Failed to reconnect downstream", "client", c.name, "err", redact.Error(rErr))
		return nil
	}
	live := c.getClient()
	if live == nil || live == raw {
		return nil
	}
	return live
}
