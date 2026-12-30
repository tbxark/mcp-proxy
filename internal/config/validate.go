package config

import (
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"github.com/tbxark/mcp-proxy/internal/redact"
)

func validateConfig(cfg *Config) error {
	if cfg == nil || cfg.Proxy == nil {
		return errors.New("mcpProxy is required")
	}
	proxy := cfg.Proxy
	if _, err := parseHTTPURL("mcpProxy.baseURL", proxy.BaseURL); err != nil {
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
	if proxy.Type != ProxySSE && proxy.Type != ProxyStreamableHTTP {
		return fmt.Errorf("mcpProxy.type must be %q or %q", ProxySSE, ProxyStreamableHTTP)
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

	routes := make(map[string]string, len(cfg.Servers))
	for name, serverConfig := range cfg.Servers {
		if err := validateServerName(name); err != nil {
			return err
		}
		label := redact.ServerName(name)
		field := fmt.Sprintf("mcpServers[%q]", label)
		if serverConfig == nil {
			return fmt.Errorf("%s cannot be null", field)
		}
		if serverConfig.Enabled() {
			route := ServerRoute(name)
			if previous, ok := routes[route]; ok {
				return fmt.Errorf("%s: route conflicts with mcpServers[%q]", field, previous)
			}
			routes[route] = label
		}
		if err := validateServer(field, label, serverConfig); err != nil {
			return err
		}
	}
	return nil
}

func validateServer(field, label string, s *Server) error {
	if _, err := s.ResolveTransport(); err != nil {
		return fmt.Errorf("%s: %w", field, err)
	}
	if s.URL != "" {
		u, err := parseHTTPURL(field+".url", s.URL)
		if err != nil {
			return err
		}
		// Some providers only accept a credential in the query. Keep
		// supporting them, but warn without exposing the URL.
		if u.RawQuery != "" {
			slog.Warn("Downstream URL contains a query string; prefer credentials in headers when the server supports them, since a query credential can appear in transport errors and access logs",
				"server", label, "field", field+".url")
		}
	}
	if err := validateOptions(field+".options", s.Options); err != nil {
		return err
	}
	return validateOAuth(field, s.OAuth)
}

// validateDuration rejects negative durations; everything else is valid.
func validateDuration(field string, d Duration) error {
	if d < 0 {
		return fmt.Errorf("%s cannot be negative", field)
	}
	return nil
}

func parseHTTPURL(field, rawURL string) (*url.URL, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		// Do not echo the URL or the parser's reason. net/url truncates a
		// malformed URL at the first '#', after which a credential can look
		// like a port ("https://user:SECRET#frag@h/p" yields `invalid port
		// ":SECRET"`), so neither the URL nor the reason can be redacted
		// reliably.
		return nil, fmt.Errorf("%s is invalid: the value is not a parseable URL", field)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, fmt.Errorf("%s must be an absolute http(s) URL", field)
	}
	return u, nil
}

func validateOptions(field string, options *Options) error {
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
func validateFilter(field string, filter *Filter) error {
	if filter == nil {
		return nil
	}
	mode := FilterMode(strings.ToLower(string(filter.Mode)))
	if mode != FilterAllow && mode != FilterBlock {
		return fmt.Errorf("%s.mode must be %q or %q", field, FilterAllow, FilterBlock)
	}
	if mode == FilterAllow && len(filter.List) == 0 {
		return fmt.Errorf("%s.list cannot be empty in allow mode", field)
	}
	for i, name := range filter.List {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%s.list[%d] cannot be empty", field, i)
		}
	}
	return nil
}

func validateOAuth(field string, auth *OAuth) error {
	if auth == nil {
		return nil
	}
	if auth.ClientID == "" && auth.ClientSecret != "" {
		return fmt.Errorf("%s.oauth.clientSecret requires clientId", field)
	}
	callbackListen := auth.CallbackListen
	if callbackListen != "" {
		if auth.RedirectURI == "" {
			return fmt.Errorf("%s.oauth.callbackListen requires redirectUri", field)
		}
		if _, err := ParseCallbackListen(callbackListen); err != nil {
			return fmt.Errorf("%s.oauth.callbackListen: %w", field, err)
		}
	}
	redirectURI := auth.RedirectURL()
	if _, _, err := ParseRedirectURI(redirectURI, callbackListen != ""); err != nil {
		return fmt.Errorf("%s.oauth.redirectUri: %w", field, err)
	}
	if metadataURL := auth.AuthServerMetadataURL; metadataURL != "" {
		if _, err := parseHTTPURL(field+".oauth.authServerMetadataUrl", metadataURL); err != nil {
			return err
		}
	}
	return nil
}
