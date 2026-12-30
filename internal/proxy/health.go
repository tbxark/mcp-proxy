package proxy

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tbxark/mcp-proxy/internal/redact"
)

// clientHealth is the last known state of a downstream connection.
//
// A client that never connected stays healthUnknown and is left out of the
// readiness report: a server that is misconfigured or down at startup must not
// keep the whole proxy out of rotation, since the other servers still work. One
// that connected and later broke does report unhealthy, because that is a
// regression a load balancer should route around.
type clientHealth int32

const (
	healthUnknown clientHealth = iota
	healthOK
	healthFailed
)

func (c *downstream) Health() clientHealth {
	return clientHealth(c.health.Load())
}

// pingTimeout bounds a single probe, so a downstream that accepts the request
// and then stalls cannot block the health loop until shutdown.
const pingTimeout = 10 * time.Second

// probe liveness of a downstream connection. Protocol version 2026-07-28
// removed ping: the stateless protocol core has no connection to keep alive,
// and mcp-go's client answers its Ping with an immediate nil on a modern
// connection, which would make every probe look healthy. A real request
// doubles as the probe there. The failure classification is unchanged: a
// transport error means the connection is broken, while a JSON-RPC error
// response proves the downstream answered. Read just one page.
func (c *downstream) probe(ctx context.Context, cl *client.Client) error {
	if cl == nil {
		return errors.New("downstream is not connected")
	}
	ctx, cancel := c.withRemoteTimeout(ctx)
	defer cancel()
	if mcp.IsModernProtocol(cl.ProtocolVersion()) {
		caps := cl.GetServerCapabilities()
		if caps.Tools == nil && caps.Prompts != nil {
			_, err := cl.ListPromptsByPage(ctx, mcp.ListPromptsRequest{})
			return err
		}
		if caps.Tools == nil && caps.Resources != nil {
			_, err := cl.ListResourcesByPage(ctx, mcp.ListResourcesRequest{})
			return err
		}
		_, err := cl.ListToolsByPage(ctx, mcp.ListToolsRequest{})
		return err
	}
	// Ping is deprecated because it is a no-op on modern connections - which is
	// exactly why probe() only reaches it on legacy ones. There is no
	// replacement liveness call for servers older than 2026-07-28.
	//lint:ignore SA1019 Legacy protocol connections still require ping.
	return cl.Ping(ctx) //nolint:staticcheck // Required for legacy MCP.
}

// pingFailureThreshold is how many probes in a row have to fail before the
// connection counts as broken. One is not enough: a single-threaded downstream
// (the common shape for Python and Node stdio servers) busy with a long tool
// call answers no pings at all, and taking the whole proxy out of rotation for
// that would pull a pod mid-request.
const pingFailureThreshold = 3

// isTransportFailure reports whether err means the connection itself is
// broken. A downstream that answers with a JSON-RPC error is still alive - it
// may simply not implement ping - so only transport errors count as unhealthy.
func isTransportFailure(err error) bool {
	var transportErr *transport.Error
	return errors.As(err, &transportErr)
}

// repeatedFailureLogEvery is how often a failure that keeps repeating past
// pingFailureThreshold is logged at WARN; the others go to DEBUG.
const repeatedFailureLogEvery = 20

// shouldLogRepeatedFailure reports whether the failCount-th consecutive probe
// failure deserves a WARN line.
func shouldLogRepeatedFailure(failCount int) bool {
	return failCount <= pingFailureThreshold || failCount%repeatedFailureLogEvery == 0
}

// markHealth ignores late results from an already replaced connection.
func (c *downstream) markHealth(raw *client.Client, health clientHealth) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if raw == c.client {
		c.health.Store(int32(health))
	}
}

func (c *downstream) startPingTask(ctx context.Context) {
	ticker := time.NewTicker(c.conf.Options.ProbeInterval())
	defer ticker.Stop()

	failCount := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
		raw := c.getClient()
		err := c.probe(pingCtx, raw)
		cancel()
		if ctx.Err() != nil {
			return
		}
		if raw != c.getClient() {
			failCount = 0
			continue
		}
		lost := c.sessionLost(raw, err)
		if !lost && !isTransportFailure(err) {
			if err != nil {
				slog.Debug("MCP health probe answered with an error", "client", c.name, "err", redact.Error(err))
			}
			if failCount > 0 {
				slog.Info("MCP health probe recovered", "client", c.name, "failures", failCount)
				failCount = 0
			}
			c.markHealth(raw, healthOK)
			continue
		}

		failCount++
		logFailure := slog.Debug
		if shouldLogRepeatedFailure(failCount) {
			logFailure = slog.Warn
		}
		logFailure("MCP health probe failed", "client", c.name, "err", redact.Error(err), "failures", failCount)
		// A lost session is definitive. A busy server can miss a probe.
		if !lost && failCount < pingFailureThreshold {
			continue
		}
		c.markHealth(raw, healthFailed)
		if !c.conf.Options.ShouldReconnect() {
			continue
		}
		// A restarted stateless server can answer a probe on the old
		// transport with a completely different catalog. Once failed, keep
		// rebuilding until discovery succeeds or another caller replaces it.
		if !c.rebuildFailedClient(ctx, raw, ticker.C, failCount) {
			return
		}
		failCount = 0
	}
}

func (c *downstream) rebuildFailedClient(ctx context.Context, raw *client.Client, ticks <-chan time.Time, failures int) bool {
	for ctx.Err() == nil {
		err := c.connect(ctx, raw)
		if errors.Is(err, errClientClosed) || c.closed.Load() || ctx.Err() != nil {
			return false
		}
		if err == nil {
			slog.Info("Reconnected downstream", "client", c.name, "afterFailures", failures)
			return true
		}
		logFailure := slog.Debug
		if shouldLogRepeatedFailure(failures) {
			logFailure = slog.Warn
		}
		logFailure("Failed to reconnect downstream", "client", c.name, "err", redact.Error(err), "failures", failures)
		failures++
		select {
		case <-ctx.Done():
			return false
		case <-ticks:
		}
	}
	return false
}
