// Package config loads and validates proxy and downstream settings.
package config

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/tbxark/optional-go"
)

// Config is the JSON configuration shared by all CLI commands.
type Config struct {
	Proxy   *Proxy             `json:"mcpProxy"`
	Servers map[string]*Server `json:"mcpServers"`
}

// Proxy describes the HTTP listener and defaults for all routes.
type Proxy struct {
	BaseURL string    `json:"baseURL"`
	Addr    string    `json:"addr"`
	Name    string    `json:"name"`
	Version string    `json:"version"`
	Type    ProxyType `json:"type,omitempty"`
	Options *Options  `json:"options,omitempty"`
	// StartupGracePeriod bounds how long /_readyz reports "initializing" while
	// clients are still connecting. See StartupGrace.
	StartupGracePeriod Duration `json:"startupGracePeriod,omitempty"`
}

// Server describes one downstream and its route-specific options.
type Server struct {
	TransportType Transport `json:"transportType,omitempty"`

	// Stdio
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`

	// SSE or Streamable HTTP
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Timeout Duration          `json:"timeout,omitempty"`
	OAuth   *OAuth            `json:"oauth,omitempty"`

	Options *Options `json:"options,omitempty"`
}

// Enabled returns whether a configured server participates in startup and readiness.
func (s *Server) Enabled() bool {
	return s != nil && (s.Options == nil || !s.Options.Disabled)
}

// Options are inherited from the proxy unless explicitly overridden.
type Options struct {
	PanicIfInvalid optional.Field[bool] `json:"panicIfInvalid"`
	LogEnabled     optional.Field[bool] `json:"logEnabled"`
	AuthTokens     []string             `json:"authTokens,omitempty"`
	ToolFilter     *Filter              `json:"toolFilter,omitempty"`
	// ResourceFilter selects which resources and resource templates are
	// exposed. List entries match a resource's URI or name, or a template's
	// uriTemplate or name.
	ResourceFilter *Filter `json:"resourceFilter,omitempty"`
	// PromptFilter selects which prompts are exposed, by prompt name, with
	// the same semantics as ResourceFilter.
	PromptFilter *Filter `json:"promptFilter,omitempty"`
	Disabled     bool    `json:"disabled,omitempty"`
	// PingInterval is how often this connection is probed to keep it alive and
	// to notice that it died; it sets how quickly /_readyz reports degraded.
	PingInterval Duration `json:"pingInterval,omitempty"`
	// AutoReconnect makes a downstream self-heal: a server that is unreachable
	// at startup is retried until it connects (instead of never mounting), and
	// a connection that drops is rebuilt rather than left degraded. It is off
	// by default, because the previous behaviour — report the downstream as
	// unhealthy and let a load balancer route around the proxy — is the safer
	// default for an orchestrator that restarts the pod. See docs/CONFIGURATION.md.
	AutoReconnect optional.Field[bool] `json:"autoReconnect"`
	// ReconnectInterval is the gap between connection attempts while a
	// downstream is unreachable. Defaults to 15s when unset.
	ReconnectInterval Duration `json:"reconnectInterval,omitempty"`
}

// OAuth configures mcp-proxy as an OAuth client of a downstream
// remote MCP server, for servers that require interactive OAuth and don't
// accept a static bearer token (e.g. Notion's hosted MCP). ClientID/Secret
// may be left empty to use RFC 7591 dynamic client registration, which the
// authorize flow performs automatically on first run.
type OAuth struct {
	ClientID     string   `json:"clientId,omitempty"`
	ClientSecret string   `json:"clientSecret,omitempty"`
	RedirectURI  string   `json:"redirectUri,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	PKCEDisabled bool     `json:"pkceDisabled,omitempty"`
	// AuthServerMetadataURL overrides automatic discovery when the
	// provider publishes its metadata at a nonstandard URL.
	AuthServerMetadataURL string `json:"authServerMetadataUrl,omitempty"`
	// CallbackListen is the loopback host:port the callback listener binds
	// to, for when RedirectURI is not the listener's own address but one a
	// reverse proxy on the same host serves and forwards here. Empty keeps
	// the default, where the listener binds to the host and port of
	// RedirectURI.
	CallbackListen string `json:"callbackListen,omitempty"`

	storageScope string // Derived from the config source and OAuth destination.
}

// FilterMode selects how a Filter's list is applied.
type FilterMode string

const (
	FilterAllow FilterMode = "allow"
	FilterBlock FilterMode = "block"
)

// Filter is the allow/block list shape shared by toolFilter,
// resourceFilter and promptFilter.
type Filter struct {
	Mode FilterMode `json:"mode,omitempty"`
	List []string   `json:"list,omitempty"`
}

// Duration is a time.Duration decoded from a JSON string like "30s". A bare
// JSON number is rejected rather than read as nanoseconds: it reads as seconds
// to almost everyone, and a bare 30 used to silently become 30 nanoseconds.
type Duration time.Duration

func (d *Duration) UnmarshalJSON(data []byte) error {
	var value any
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch v := value.(type) {
	case string:
		parsed, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid duration %q: %w", v, err)
		}
		*d = Duration(parsed)
	case nil:
		// An explicit null means "unset", exactly like leaving the key out.
	default:
		return fmt.Errorf(`duration must be a string like "30s", got %s`, data)
	}
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) {
	return json.Marshal(time.Duration(d).String())
}
