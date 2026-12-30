package config

import "time"

const (
	// defaultPingInterval is how often a downstream connection is probed when
	// options.pingInterval is unset.
	defaultPingInterval = 30 * time.Second
	// defaultStartupGracePeriod is how long readiness waits for every client to
	// connect when mcpProxy.startupGracePeriod is unset.
	defaultStartupGracePeriod = 30 * time.Second
	// defaultReconnectInterval is the gap between connection attempts while a
	// downstream is unreachable, when options.reconnectInterval is unset.
	defaultReconnectInterval = 15 * time.Second
)

// ProbeInterval returns the probe period for a server, falling back to the
// default when unset.
func (o *Options) ProbeInterval() time.Duration {
	if o != nil && o.PingInterval > 0 {
		return time.Duration(o.PingInterval)
	}
	return defaultPingInterval
}

// StartupGrace returns how long the proxy waits for stragglers before it
// reports ready anyway, falling back to the default when unset.
func (c *Proxy) StartupGrace() time.Duration {
	if c != nil && c.StartupGracePeriod > 0 {
		return time.Duration(c.StartupGracePeriod)
	}
	return defaultStartupGracePeriod
}

// ReconnectDelay returns the gap between connection attempts for a server,
// falling back to the default when unset.
func (o *Options) ReconnectDelay() time.Duration {
	if o != nil && o.ReconnectInterval > 0 {
		return time.Duration(o.ReconnectInterval)
	}
	return defaultReconnectInterval
}

// ShouldReconnect reports whether automatic recovery is enabled.
func (o *Options) ShouldReconnect() bool {
	return o != nil && o.AutoReconnect.OrElse(false)
}

// FailFast reports whether a failed start is fatal for the process.
func (o *Options) FailFast() bool {
	return o != nil && o.PanicIfInvalid.OrElse(false)
}

// LogRequests reports whether request logging is enabled.
func (o *Options) LogRequests() bool {
	return o != nil && o.LogEnabled.OrElse(false)
}

// An explicit empty authTokens slice clears inherited credentials. The
// optional booleans likewise distinguish a missing value from false.
func (o *Options) inherit(defaults *Options) {
	if o.AuthTokens == nil {
		o.AuthTokens = defaults.AuthTokens
	}
	if !o.PanicIfInvalid.Present() {
		o.PanicIfInvalid = defaults.PanicIfInvalid
	}
	if !o.LogEnabled.Present() {
		o.LogEnabled = defaults.LogEnabled
	}
	if o.PingInterval == 0 {
		o.PingInterval = defaults.PingInterval
	}
	if !o.AutoReconnect.Present() {
		o.AutoReconnect = defaults.AutoReconnect
	}
	if o.ReconnectInterval == 0 {
		o.ReconnectInterval = defaults.ReconnectInterval
	}
	if o.ToolFilter == nil {
		o.ToolFilter = defaults.ToolFilter
	}
	if o.ResourceFilter == nil {
		o.ResourceFilter = defaults.ResourceFilter
	}
	if o.PromptFilter == nil {
		o.PromptFilter = defaults.PromptFilter
	}
}
