package proxy

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// Legacy connections push changes without an opt-in. Stdio is also
// bidirectional and subscriptions/listen would block its serial reader.
func (c *downstream) subscribeCatalog(raw *client.Client, caps mcp.ServerCapabilities) context.CancelFunc {
	stdio := c.conf.TransportType == config.TransportStdio
	if c.lifeCtx == nil || stdio || !mcp.IsModernProtocol(raw.ProtocolVersion()) {
		return nil
	}
	filter := mcp.SubscriptionFilter{
		ToolsListChanged:     caps.Tools != nil && caps.Tools.ListChanged,
		PromptsListChanged:   caps.Prompts != nil && caps.Prompts.ListChanged,
		ResourcesListChanged: caps.Resources != nil && caps.Resources.ListChanged,
	}
	if filter.IsEmpty() {
		return nil
	}

	// Prefer subscribing before discovery, so a change between the first
	// list and the first acknowledgement cannot be missed. Subscriptions
	// are optional: a slow or silent listener must not hold up startup.
	ctx, cancel := context.WithCancel(c.lifeCtx)
	wait := 100 * time.Millisecond
	if c.conf.Timeout > 0 {
		wait = min(wait, time.Duration(c.conf.Timeout))
	}
	initial, proceed := context.WithTimeout(ctx, wait)
	defer proceed()
	raw.OnNotification(func(n mcp.JSONRPCNotification) {
		if n.Method != mcp.MethodNotificationSubscriptionsAcknowledged {
			return
		}
		if initial.Err() == nil {
			proceed()
			return // the upcoming discovery already covers this stream
		}
		// A late first acknowledgement or a replacement stream must catch
		// up on changes missed before the subscription became active.
		if filter.ToolsListChanged {
			c.queueRefresh(raw, mcp.MethodNotificationToolsListChanged)
		}
		if filter.PromptsListChanged {
			c.queueRefresh(raw, mcp.MethodNotificationPromptsListChanged)
		}
		if filter.ResourcesListChanged {
			c.queueRefresh(raw, mcp.MethodNotificationResourcesListChanged)
		}
	})
	go func() {
		delay := time.Second
		for ctx.Err() == nil {
			started := time.Now()
			err := raw.Listen(ctx, filter)
			proceed()
			if ctx.Err() != nil || errors.Is(err, mcp.ErrMethodNotFound) || client.IsOAuthAuthorizationRequiredError(err) {
				return
			}
			if time.Since(started) >= 30*time.Second {
				delay = time.Second
			}
			slog.Debug("Reopening notification stream", "client", c.name, "err", redact.Error(err), "retryIn", delay)
			if !retryWait(ctx, delay) {
				return
			}
			delay = min(delay*2, 30*time.Second)
		}
	}()
	<-initial.Done()
	return cancel
}

func (c *downstream) watchNotifications(raw *client.Client) {
	if c.mcpServer == nil {
		return
	}
	raw.OnNotification(func(n mcp.JSONRPCNotification) {
		c.queueRefresh(raw, n.Method)
	})
}

// Never block the reader on a list request. Coalesce bursts while a
// refresh waits, allowing one follow-up when the catalog changes mid-list.
func (c *downstream) queueRefresh(raw *client.Client, method string) {
	var refresh func(context.Context, *server.MCPServer) error
	switch method {
	case string(mcp.MethodNotificationToolsListChanged):
		refresh = func(ctx context.Context, srv *server.MCPServer) error {
			return c.addToolsToServer(ctx, raw, srv)
		}
	case string(mcp.MethodNotificationPromptsListChanged):
		refresh = c.addPromptsToServer
	case string(mcp.MethodNotificationResourcesListChanged):
		refresh = func(ctx context.Context, srv *server.MCPServer) error {
			return errors.Join(c.addResourcesToServer(ctx, srv), c.addResourceTemplatesToServer(ctx, srv))
		}
	default:
		return
	}
	key := struct {
		raw    *client.Client
		method string
	}{raw, method}
	if _, queued := c.pendingRefresh.LoadOrStore(key, struct{}{}); queued {
		return
	}
	go func() {
		c.connectMu.Lock()
		defer c.connectMu.Unlock()
		c.pendingRefresh.Delete(key)
		// Recheck ownership after a concurrent reconnect has finished.
		if raw != c.getClient() || c.closed.Load() || c.mcpServer == nil || c.lifeCtx == nil || c.lifeCtx.Err() != nil {
			return
		}
		ctx, cancel := context.WithTimeout(c.lifeCtx, catalogTimeout)
		defer cancel()
		if err := c.registerCatalogSafely(func() error { return refresh(ctx, c.mcpServer) }); err != nil {
			slog.Warn("Failed to refresh downstream catalog", "client", c.name, "method", method, "err", redact.Error(err))
		}
	}()
}
