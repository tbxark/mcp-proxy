package main

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	nethttp "net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode"

	"github.com/go-sphere/confstore"
	"github.com/go-sphere/confstore/codec"
	"github.com/go-sphere/confstore/provider"
	"github.com/go-sphere/confstore/provider/file"
	"github.com/go-sphere/confstore/provider/http"
	"github.com/tbxark/optional-go"
)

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

type StdioMCPClientConfig struct {
	Command string            `json:"command"`
	Env     map[string]string `json:"env"`
	Args    []string          `json:"args"`
	Timeout Duration          `json:"timeout"`
}

type SSEMCPClientConfig struct {
	URL     string             `json:"url"`
	Headers map[string]string  `json:"headers"`
	Timeout Duration           `json:"timeout"`
	OAuth   *OAuthClientConfig `json:"oauth,omitempty"`
}

type StreamableMCPClientConfig struct {
	URL     string             `json:"url"`
	Headers map[string]string  `json:"headers"`
	Timeout Duration           `json:"timeout"`
	OAuth   *OAuthClientConfig `json:"oauth,omitempty"`

	// httpClient replaces mcp-go's default HTTP client when set. It is not
	// part of the config schema; see elicitationHTTPClient.
	httpClient *nethttp.Client
}

// OAuthClientConfig configures mcp-proxy as an OAuth client of a downstream
// remote MCP server, for servers that require interactive OAuth and don't
// accept a static bearer token (e.g. Notion's hosted MCP). ClientID/Secret
// may be left empty to use RFC 7591 dynamic client registration, which the
// authorize flow performs automatically on first run.
type OAuthClientConfig struct {
	ClientID     string   `json:"clientId,omitempty"`
	ClientSecret string   `json:"clientSecret,omitempty"`
	RedirectURI  string   `json:"redirectUri,omitempty"`
	Scopes       []string `json:"scopes,omitempty"`
	PKCEDisabled bool     `json:"pkceDisabled,omitempty"`
	// AuthServerMetadataURL overrides discovery of the authorization
	// server's metadata document. Needed when the server's
	// authorization_servers entry (RFC 9728) has a non-empty path
	// component: mcp-go's discovery always appends
	// "/.well-known/oauth-authorization-server" after the full issuer
	// URL (OpenID Connect Discovery 1.0 convention), but RFC 8414
	// requires inserting it before the path when one is present, and
	// some providers (e.g. Datadog) only serve it at the RFC 8414
	// location.
	AuthServerMetadataURL string `json:"authServerMetadataUrl,omitempty"`
	// CallbackListen is the loopback host:port the callback listener binds
	// to, for when RedirectURI is not the listener's own address but one a
	// reverse proxy on the same host serves and forwards here. Empty keeps
	// the default, where the listener binds to the host and port of
	// RedirectURI.
	CallbackListen string `json:"callbackListen,omitempty"`

	// ignoreSavedClient makes buildOAuthConfig leave out the dynamically
	// registered client saved on disk. -authorize sets it when that client
	// has to be replaced. It is not part of the config schema.
	ignoreSavedClient bool
}

const defaultOAuthRedirectURI = "http://localhost:8090/oauth/callback"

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

// pingInterval returns the probe period for a server, falling back to the
// default when unset.
func (o *OptionsV2) pingInterval() time.Duration {
	if o != nil && o.PingInterval > 0 {
		return time.Duration(o.PingInterval)
	}
	return defaultPingInterval
}

// startupGrace returns how long the proxy waits for stragglers before it
// reports ready anyway, falling back to the default when unset.
func (c *MCPProxyConfigV2) startupGrace() time.Duration {
	if c != nil && c.StartupGracePeriod > 0 {
		return time.Duration(c.StartupGracePeriod)
	}
	return defaultStartupGracePeriod
}

// reconnectInterval returns the gap between connection attempts for a server,
// falling back to the default when unset.
func (o *OptionsV2) reconnectInterval() time.Duration {
	if o != nil && o.ReconnectInterval > 0 {
		return time.Duration(o.ReconnectInterval)
	}
	return defaultReconnectInterval
}

// autoReconnect reports whether this server self-heals. It is nil-safe so a
// Client built without Options (which newMCPClient permits) does not panic in
// the ping task.
func (o *OptionsV2) autoReconnect() bool {
	return o != nil && o.AutoReconnect.OrElse(false)
}

// forwardElicitation reports whether questions are passed on although one side
// is older than 2026-07-28. It is nil-safe for the same reason as autoReconnect.
func (o *OptionsV2) forwardElicitation() bool {
	return o != nil && o.ForwardElicitation.OrElse(false)
}

// panicIfInvalid reports whether a failed start is fatal for the process. It is
// nil-safe for the same reason as autoReconnect.
func (o *OptionsV2) panicIfInvalid() bool {
	return o != nil && o.PanicIfInvalid.OrElse(false)
}

// logEnabled reports whether request logging is on. It is nil-safe like the two
// above, so the route setup does not depend on Options having been defaulted.
func (o *OptionsV2) logEnabled() bool {
	return o != nil && o.LogEnabled.OrElse(false)
}

type MCPClientType string

const (
	MCPClientTypeStdio      MCPClientType = "stdio"
	MCPClientTypeSSE        MCPClientType = "sse"
	MCPClientTypeStreamable MCPClientType = "streamable-http"
)

type MCPServerType string

const (
	MCPServerTypeSSE        MCPServerType = "sse"
	MCPServerTypeStreamable MCPServerType = "streamable-http"
)

// ---- V2 ----

// FilterMode selects how a FilterConfig's list is applied.
type FilterMode string

const (
	FilterModeAllow FilterMode = "allow"
	FilterModeBlock FilterMode = "block"
)

// FilterConfig is the allow/block list shape shared by toolFilter,
// resourceFilter and promptFilter.
type FilterConfig struct {
	Mode FilterMode `json:"mode,omitempty"`
	List []string   `json:"list,omitempty"`
}

type OptionsV2 struct {
	PanicIfInvalid optional.Field[bool] `json:"panicIfInvalid"`
	LogEnabled     optional.Field[bool] `json:"logEnabled"`
	AuthTokens     []string             `json:"authTokens,omitempty"`
	ToolFilter     *FilterConfig        `json:"toolFilter,omitempty"`
	// ResourceFilter selects which resources and resource templates are
	// exposed. List entries match a resource's URI or name, or a template's
	// uriTemplate or name.
	ResourceFilter *FilterConfig `json:"resourceFilter,omitempty"`
	// PromptFilter selects which prompts are exposed, by prompt name, with
	// the same semantics as ResourceFilter.
	PromptFilter *FilterConfig `json:"promptFilter,omitempty"`
	Disabled     bool          `json:"disabled,omitempty"`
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
	// ForwardElicitation passes on questions to the user when the downstream or
	// the caller predates 2026-07-28; between two modern sides it takes no
	// option. It is off by default, because an older downstream learns what its
	// client supports once for the shared connection: a server that would have
	// done without for a caller that cannot be asked asks it anyway. See
	// docs/CONFIGURATION.md.
	ForwardElicitation optional.Field[bool] `json:"forwardElicitation"`
}

type MCPProxyConfigV2 struct {
	BaseURL string        `json:"baseURL"`
	Addr    string        `json:"addr"`
	Name    string        `json:"name"`
	Version string        `json:"version"`
	Type    MCPServerType `json:"type,omitempty"`
	Options *OptionsV2    `json:"options,omitempty"`
	// StartupGracePeriod bounds how long /_readyz reports "initializing" while
	// clients are still connecting. See startupGrace.
	StartupGracePeriod Duration `json:"startupGracePeriod,omitempty"`
}

type MCPClientConfigV2 struct {
	TransportType MCPClientType `json:"transportType,omitempty"`

	// Stdio
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`

	// SSE or Streamable HTTP
	URL     string             `json:"url,omitempty"`
	Headers map[string]string  `json:"headers,omitempty"`
	Timeout Duration           `json:"timeout,omitempty"`
	OAuth   *OAuthClientConfig `json:"oauth,omitempty"`

	Options *OptionsV2 `json:"options,omitempty"`
}

func parseMCPClientConfigV2(conf *MCPClientConfigV2) (any, error) {
	if conf == nil {
		return nil, errors.New("server config is null")
	}
	if conf.Command != "" && conf.URL != "" {
		return nil, errors.New("command and url are mutually exclusive")
	}

	transportType := conf.TransportType
	if transportType == "" {
		switch {
		case conf.Command != "":
			transportType = MCPClientTypeStdio
		case conf.URL != "":
			transportType = MCPClientTypeStreamable
		default:
			return nil, errors.New("command or url is required")
		}
	}

	// timeout is only read by the HTTP transports below, so it is validated
	// there: a stray "timeout" on a stdio entry (easy to copy in from a Claude
	// config) is discarded, and must not abort startup.
	switch transportType {
	case MCPClientTypeStdio:
		if conf.Command == "" {
			return nil, errors.New("command is required for stdio transport")
		}
		if conf.OAuth != nil {
			return nil, errors.New("oauth is not supported for stdio transport")
		}
		if err := validateDuration("timeout", conf.Timeout); err != nil {
			return nil, err
		}
		return &StdioMCPClientConfig{
			Command: conf.Command,
			Env:     conf.Env,
			Args:    conf.Args,
			Timeout: conf.Timeout,
		}, nil
	case MCPClientTypeSSE:
		if conf.URL == "" {
			return nil, errors.New("url is required for sse transport")
		}
		if err := validateDuration("timeout", conf.Timeout); err != nil {
			return nil, err
		}
		return &SSEMCPClientConfig{
			URL:     conf.URL,
			Headers: conf.Headers,
			Timeout: conf.Timeout,
			OAuth:   conf.OAuth,
		}, nil
	case MCPClientTypeStreamable:
		if conf.URL == "" {
			return nil, errors.New("url is required for streamable-http transport")
		}
		if err := validateDuration("timeout", conf.Timeout); err != nil {
			return nil, err
		}
		return &StreamableMCPClientConfig{
			URL:     conf.URL,
			Headers: conf.Headers,
			Timeout: conf.Timeout,
			OAuth:   conf.OAuth,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported transportType %q", conf.TransportType)
	}
}

// validateDuration rejects negative durations; everything else is valid.
func validateDuration(field string, d Duration) error {
	if d < 0 {
		return fmt.Errorf("%s cannot be negative", field)
	}
	return nil
}

func validateHTTPURL(field, rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil {
		// Do not echo the URL or the parser's reason. net/url truncates a
		// malformed URL at the first '#', after which a credential can look
		// like a port ("https://user:SECRET#frag@h/p" yields `invalid port
		// ":SECRET"`), so neither the URL nor the reason can be redacted
		// reliably.
		return fmt.Errorf("%s is invalid: the value is not a parseable URL", field)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("%s must be an absolute http(s) URL", field)
	}
	return nil
}

func validateOptions(field string, options *OptionsV2) error {
	if options == nil {
		return nil
	}
	if err := validateDuration(field+".pingInterval", options.PingInterval); err != nil {
		return err
	}
	if err := validateDuration(field+".reconnectInterval", options.ReconnectInterval); err != nil {
		return err
	}
	for i, token := range options.AuthTokens {
		if strings.TrimSpace(token) == "" {
			return fmt.Errorf("%s.authTokens[%d] cannot be empty", field, i)
		}
	}
	if err := validateFilter(field+".toolFilter", options.ToolFilter); err != nil {
		return err
	}
	if err := validateFilter(field+".resourceFilter", options.ResourceFilter); err != nil {
		return err
	}
	return validateFilter(field+".promptFilter", options.PromptFilter)
}

// validateFilter checks one allow/block list. A nil filter is valid and means
// "no filtering".
func validateFilter(field string, filter *FilterConfig) error {
	if filter == nil {
		return nil
	}
	mode := FilterMode(strings.ToLower(string(filter.Mode)))
	if mode != FilterModeAllow && mode != FilterModeBlock {
		return fmt.Errorf("%s.mode must be %q or %q", field, FilterModeAllow, FilterModeBlock)
	}
	if mode == FilterModeAllow && len(filter.List) == 0 {
		return fmt.Errorf("%s.list cannot be empty in allow mode", field)
	}
	for i, name := range filter.List {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%s.list[%d] cannot be empty", field, i)
		}
	}
	return nil
}

// serverNameForbiddenChars are rejected in server names: "{" and "}" are
// wildcard syntax in http.ServeMux patterns, and "\" is a separator only by
// accident.
const serverNameForbiddenChars = `\{}`

// validateServerName ensures a name is usable as a URL path. Every server is
// mounted at path.Join(baseURL.Path, name), so a name that does not survive
// path cleaning unchanged ("..", "." or empty segments) could escape the base
// path or collide with another server's route - and a route collision makes
// http.ServeMux.Handle panic once both clients connect.
//
// Whitespace is rejected for the same reason: http.ServeMux reads the text
// before the first space in a pattern as an HTTP method, so "/my server/" does
// not register a route, it panics ("invalid method").
//
// Multi-segment names stay legal: docs/USAGE.md suggests "<server>/<token>" as
// a way to carry a token in the route for clients that cannot set headers.
func validateServerName(name string) error {
	if name == "" {
		return errors.New("mcpServers contains an empty server name")
	}
	if strings.ContainsAny(name, serverNameForbiddenChars) {
		return fmt.Errorf("mcpServers[%q]: name is part of a URL route and cannot contain any of %q", name, serverNameForbiddenChars)
	}
	if path.Join("/", name) != "/"+name {
		return fmt.Errorf("mcpServers[%q]: name must be a clean relative path, without %q, %q, a leading %q, or empty segments", name, "..", ".", "/")
	}
	for _, r := range name {
		if unicode.IsSpace(r) {
			return fmt.Errorf("mcpServers[%q]: name is part of a URL route and cannot contain whitespace", name)
		}
		if unicode.IsControl(r) {
			return fmt.Errorf("mcpServers[%q]: name cannot contain control characters", name)
		}
	}
	return nil
}

func validateConfig(config *Config) error {
	if config == nil || config.McpProxy == nil {
		return errors.New("mcpProxy is required")
	}
	proxy := config.McpProxy
	if err := validateHTTPURL("mcpProxy.baseURL", proxy.BaseURL); err != nil {
		return err
	}
	if strings.TrimSpace(proxy.Addr) == "" {
		return errors.New("mcpProxy.addr is required")
	}
	if strings.TrimSpace(proxy.Name) == "" {
		return errors.New("mcpProxy.name is required")
	}
	if strings.TrimSpace(proxy.Version) == "" {
		return errors.New("mcpProxy.version is required")
	}
	if proxy.Type != MCPServerTypeSSE && proxy.Type != MCPServerTypeStreamable {
		return fmt.Errorf("mcpProxy.type must be %q or %q", MCPServerTypeSSE, MCPServerTypeStreamable)
	}
	if err := validateDuration("mcpProxy.startupGracePeriod", proxy.StartupGracePeriod); err != nil {
		return err
	}
	if proxy.Options != nil && proxy.Options.Disabled {
		return errors.New("mcpProxy.options.disabled is only valid per server")
	}
	if err := validateOptions("mcpProxy.options", proxy.Options); err != nil {
		return err
	}

	for name, serverConfig := range config.McpServers {
		if err := validateServerName(name); err != nil {
			return err
		}
		field := fmt.Sprintf("mcpServers[%q]", name)
		if serverConfig == nil {
			return fmt.Errorf("%s cannot be null", field)
		}
		if _, err := parseMCPClientConfigV2(serverConfig); err != nil {
			return fmt.Errorf("%s: %w", field, err)
		}
		if serverConfig.URL != "" {
			if err := validateHTTPURL(field+".url", serverConfig.URL); err != nil {
				return err
			}
			// A URL-query credential is redacted from the proxy's own errors
			// and logs, but it also passes through the mcp-go transports and
			// can surface in theirs, and it lands in access logs. Warn (never
			// reject: some servers, like the amap example, only accept a token
			// this way) so the operator knows to prefer headers when possible.
			if u, err := url.Parse(serverConfig.URL); err == nil && u.RawQuery != "" {
				slog.Warn("Downstream URL contains a query string; prefer credentials in headers when the server supports them, since a query credential can appear in transport errors and access logs",
					"server", name, "field", field+".url")
			}
		}
		if err := validateOptions(field+".options", serverConfig.Options); err != nil {
			return err
		}
		if serverConfig.OAuth != nil {
			if serverConfig.OAuth.ClientID == "" && serverConfig.OAuth.ClientSecret != "" {
				return fmt.Errorf("%s.oauth.clientSecret requires clientId", field)
			}
			callbackListen := serverConfig.OAuth.CallbackListen
			if callbackListen != "" {
				if serverConfig.OAuth.RedirectURI == "" {
					return fmt.Errorf("%s.oauth.callbackListen requires redirectUri", field)
				}
				if _, err := parseCallbackListen(callbackListen); err != nil {
					return fmt.Errorf("%s.oauth.callbackListen: %w", field, err)
				}
			}
			redirectURI := serverConfig.OAuth.RedirectURI
			if redirectURI == "" {
				redirectURI = defaultOAuthRedirectURI
			}
			if _, _, err := parseRedirectURI(redirectURI, callbackListen != ""); err != nil {
				return fmt.Errorf("%s.oauth.redirectUri: %w", field, err)
			}
			if metadataURL := serverConfig.OAuth.AuthServerMetadataURL; metadataURL != "" {
				if err := validateHTTPURL(field+".oauth.authServerMetadataUrl", metadataURL); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ---- Config ----

type Config struct {
	McpProxy   *MCPProxyConfigV2             `json:"mcpProxy"`
	McpServers map[string]*MCPClientConfigV2 `json:"mcpServers"`
}

func newConfProvider(path string, insecure, expandEnv bool, httpHeaders string, httpTimeout int) (provider.Provider, error) {
	if http.IsRemoteURL(path) {
		var opts []http.Option
		// Never reuse nethttp.DefaultClient here: setting Timeout on it would
		// leak this flag onto every other user of the default client.
		httpClient := &nethttp.Client{}
		if insecure {
			transport := nethttp.DefaultTransport.(*nethttp.Transport).Clone()
			transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
			httpClient.Transport = transport
		}
		if httpTimeout > 0 {
			httpClient.Timeout = time.Duration(httpTimeout) * time.Second
		}
		opts = append(opts, http.WithClient(httpClient))
		if httpHeaders != "" {
			// format: 'Key1:Value1;Key2:Value2'
			headers := make(nethttp.Header)
			for kv := range strings.SplitSeq(httpHeaders, ";") {
				parts := strings.SplitN(kv, ":", 2)
				if len(parts) == 2 {
					key := strings.TrimSpace(parts[0])
					value := strings.TrimSpace(parts[1])
					if key != "" && value != "" {
						headers.Add(key, value)
					}
				}
			}
			if len(headers) > 0 {
				opts = append(opts, http.WithHeaders(headers))
			}
		}
		pro := http.New(path, opts...)
		if expandEnv {
			return provider.NewExpandEnv(pro), nil
		} else {
			return pro, nil
		}
	}
	if file.IsLocalPath(path) {
		if expandEnv {
			return provider.NewExpandEnv(file.New(path, file.WithExpandEnv())), nil
		} else {
			return file.New(path), nil
		}
	}
	return nil, errors.New("unsupported config path")
}

func load(path string, insecure, expandEnv bool, httpHeaders string, httpTimeout int) (*Config, error) {
	pro, err := newConfProvider(path, insecure, expandEnv, httpHeaders, httpTimeout)
	if err != nil {
		return nil, err
	}
	conf, err := confstore.Load[Config](pro, codec.JsonCodec())
	if err != nil {
		return nil, err
	}

	if conf.McpProxy == nil {
		return nil, errors.New("mcpProxy is required")
	}
	if conf.McpProxy.Options == nil {
		conf.McpProxy.Options = &OptionsV2{}
	}
	for name, clientConfig := range conf.McpServers {
		if clientConfig == nil {
			return nil, fmt.Errorf("mcpServers[%q] cannot be null", name)
		}
		if clientConfig.Options == nil {
			clientConfig.Options = &OptionsV2{}
		}
		if clientConfig.Options.AuthTokens == nil {
			clientConfig.Options.AuthTokens = conf.McpProxy.Options.AuthTokens
		}
		if !clientConfig.Options.PanicIfInvalid.Present() {
			clientConfig.Options.PanicIfInvalid = conf.McpProxy.Options.PanicIfInvalid
		}
		if !clientConfig.Options.LogEnabled.Present() {
			clientConfig.Options.LogEnabled = conf.McpProxy.Options.LogEnabled
		}
		if clientConfig.Options.PingInterval == 0 {
			clientConfig.Options.PingInterval = conf.McpProxy.Options.PingInterval
		}
		if !clientConfig.Options.AutoReconnect.Present() {
			clientConfig.Options.AutoReconnect = conf.McpProxy.Options.AutoReconnect
		}
		if clientConfig.Options.ReconnectInterval == 0 {
			clientConfig.Options.ReconnectInterval = conf.McpProxy.Options.ReconnectInterval
		}
		if !clientConfig.Options.ForwardElicitation.Present() {
			clientConfig.Options.ForwardElicitation = conf.McpProxy.Options.ForwardElicitation
		}
		if clientConfig.Options.ToolFilter == nil {
			clientConfig.Options.ToolFilter = conf.McpProxy.Options.ToolFilter
		}
		if clientConfig.Options.ResourceFilter == nil {
			clientConfig.Options.ResourceFilter = conf.McpProxy.Options.ResourceFilter
		}
		if clientConfig.Options.PromptFilter == nil {
			clientConfig.Options.PromptFilter = conf.McpProxy.Options.PromptFilter
		}
	}

	if conf.McpProxy.Type == "" {
		conf.McpProxy.Type = MCPServerTypeStreamable // default to streamable-http
	}

	config := &Config{
		McpProxy:   conf.McpProxy,
		McpServers: conf.McpServers,
	}
	if err := validateConfig(config); err != nil {
		return nil, err
	}
	return config, nil
}
