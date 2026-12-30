package config

import (
	"strings"
	"testing"
	"time"
)

func validTestConfig() *Config {
	return &Config{
		Proxy: &Proxy{
			BaseURL: "http://localhost:9090",
			Addr:    ":9090",
			Name:    "test-proxy",
			Version: "test",
			Type:    ProxyStreamableHTTP,
			Options: &Options{},
		},
		Servers: map[string]*Server{
			"stdio": {
				Command: "test-server",
				Options: &Options{},
			},
		},
	}
}

func TestValidateConfig(t *testing.T) {
	t.Parallel()

	t.Run("valid", func(t *testing.T) {
		if err := validateConfig(validTestConfig()); err != nil {
			t.Fatalf("validate config: %v", err)
		}
	})

	t.Run("public OAuth redirect with callbackListen", func(t *testing.T) {
		config := validTestConfig()
		config.Servers["remote"] = &Server{
			URL:     "https://example.com/mcp",
			OAuth:   &OAuth{RedirectURI: "https://gateway.example.net/oauth/callback", CallbackListen: "127.0.0.1:8090"},
			Options: &Options{},
		}
		if err := validateConfig(config); err != nil {
			t.Fatalf("validate config: %v", err)
		}
	})

	tests := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{name: "missing host", mutate: func(c *Config) { c.Proxy.BaseURL = "http://:9090" }, wantErr: "absolute http(s) URL"},
		{name: "encoded duplicate", mutate: func(c *Config) { c.Servers["%73tdio"] = c.Servers["stdio"] }, wantErr: "route conflicts"},
		{name: "invalid base URL", mutate: func(c *Config) { c.Proxy.BaseURL = "localhost:9090" }, wantErr: "absolute http(s) URL"},
		{name: "unknown proxy type", mutate: func(c *Config) { c.Proxy.Type = "websocket" }, wantErr: "mcpProxy.type"},
		{name: "empty token", mutate: func(c *Config) { c.Servers["stdio"].Options.AuthTokens = []string{""} }, wantErr: "authTokens[0]"},
		{name: "unknown filter mode", mutate: func(c *Config) {
			c.Servers["stdio"].Options.ToolFilter = &Filter{Mode: "permit", List: []string{"tool"}}
		}, wantErr: "toolFilter.mode"},
		{name: "empty allow list", mutate: func(c *Config) {
			c.Servers["stdio"].Options.ToolFilter = &Filter{Mode: FilterAllow}
		}, wantErr: "toolFilter.list cannot be empty in allow mode"},
		{name: "proxy-level disabled", mutate: func(c *Config) {
			c.Proxy.Options = &Options{Disabled: true}
		}, wantErr: "disabled is only valid per server"},
		{name: "invalid remote URL", mutate: func(c *Config) {
			c.Servers["stdio"] = &Server{URL: "://bad", Options: &Options{}}
		}, wantErr: "is invalid"},
		{name: "non-loopback OAuth redirect", mutate: func(c *Config) {
			c.Servers["stdio"] = &Server{
				URL:     "https://example.com/mcp",
				OAuth:   &OAuth{RedirectURI: "http://0.0.0.0:8090/oauth/callback"},
				Options: &Options{},
			}
		}, wantErr: "loopback"},
		{name: "public OAuth redirect without callbackListen", mutate: func(c *Config) {
			c.Servers["stdio"] = &Server{
				URL:     "https://example.com/mcp",
				OAuth:   &OAuth{RedirectURI: "https://gateway.example.net/oauth/callback"},
				Options: &Options{},
			}
		}, wantErr: `.oauth.redirectUri: redirect URI "https://gateway.example.net/oauth/callback" must use http`},
		{name: "callbackListen without redirectUri", mutate: func(c *Config) {
			c.Servers["stdio"] = &Server{
				URL:     "https://example.com/mcp",
				OAuth:   &OAuth{CallbackListen: "127.0.0.1:8090"},
				Options: &Options{},
			}
		}, wantErr: "callbackListen requires redirectUri"},
		{name: "public callbackListen", mutate: func(c *Config) {
			c.Servers["stdio"] = &Server{
				URL:     "https://example.com/mcp",
				OAuth:   &OAuth{RedirectURI: "https://gateway.example.net/oauth/callback", CallbackListen: "0.0.0.0:8090"},
				Options: &Options{},
			}
		}, wantErr: ".oauth.callbackListen: callback listen address must use localhost or a loopback IP"},
		{name: "secret without client ID", mutate: func(c *Config) {
			c.Servers["stdio"] = &Server{
				URL:     "https://example.com/mcp",
				OAuth:   &OAuth{ClientSecret: "secret"},
				Options: &Options{},
			}
		}, wantErr: "clientSecret requires clientId"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := validTestConfig()
			tt.mutate(config)
			err := validateConfig(config)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want substring %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateServerName(t *testing.T) {
	t.Parallel()

	// "<server>/<token>" is documented in docs/USAGE.md as a way to carry a
	// token in the route, so multi-segment names have to keep working.
	valid := []string{"fetch", "amap-maps", "my_server", "server.v1", "笔记", "fetch/secret-token"}
	for _, name := range valid {
		if err := validateServerName(name); err != nil {
			t.Errorf("validateServerName(%q) = %v, want nil", name, err)
		}
	}

	// A space is not merely ugly: http.ServeMux reads the text before it as an
	// HTTP method, so registering the route panics.
	invalid := []string{
		"", ".", "..", "../etc", "a/../b", "a//b", "/leading", "trailing/",
		`a\b`, "{id}", "tab\there", "my server", "trailing ", "no\u00a0break",
	}
	for _, name := range invalid {
		if err := validateServerName(name); err == nil {
			t.Errorf("validateServerName(%q) = nil, want error", name)
		}
	}
}

// A name with a path separator escapes the proxy's base path, so validation
// has to reject it before the route is ever built.
func TestValidateConfigRejectsRouteEscapingName(t *testing.T) {
	t.Parallel()

	config := validTestConfig()
	config.Servers["../escape"] = &Server{Command: "server", Options: &Options{}}
	err := validateConfig(config)
	if err == nil || !strings.Contains(err.Error(), "clean relative path") {
		t.Fatalf("validate config error = %v, want rejection of escaping name", err)
	}
}

func TestValidateDuration(t *testing.T) {
	t.Parallel()

	if err := validateDuration("timeout", -1); err == nil {
		t.Fatal("validateDuration(-1) = nil, want an error")
	}
	for _, ok := range []Duration{0, Duration(time.Millisecond), Duration(30 * time.Second)} {
		if err := validateDuration("timeout", ok); err != nil {
			t.Errorf("validateDuration(%v) = %v, want nil", time.Duration(ok), err)
		}
	}
}

// A malformed downstream URL in config is reported by load(); the parse
// error embeds the raw URL, so it must be redacted before it is logged/printed.
func TestValidateHTTPURLRedactsMalformedURLCredential(t *testing.T) {
	t.Parallel()

	// The second shape is the one that defeated two earlier redactor attempts:
	// net/url truncates it at the '#', leaving the credential as bare userinfo
	// with no '@' to detect.
	for _, raw := range []string{
		"http://ho st/mcp?key=CFG_SECRET",
		"https://user:SUPERSECRET#frag@example.com/mcp",
		"https://user:SUPERSECRET?@example.com/mcp",
		"//user:NOSCHEMESECRET@ho st/mcp?key=Q",
		"https://user:SUPERSECRET",
	} {
		_, err := parseHTTPURL("mcpServers[\"bad\"].url", raw)
		if err == nil {
			t.Errorf("%q: expected a malformed URL to be rejected", raw)
			continue
		}
		for _, secret := range []string{"CFG_SECRET", "SUPERSECRET", "NOSCHEMESECRET"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("%q leaked %q: %s", raw, secret, err)
			}
		}
	}
}

func TestValidateConfigRejectsBadResourceAndPromptFilters(t *testing.T) {
	t.Parallel()

	for _, field := range []string{"resourceFilter", "promptFilter"} {
		for _, tc := range []struct {
			filter  *Filter
			wantErr string
		}{
			{filter: &Filter{Mode: "permit"}, wantErr: field + ".mode"},
			{filter: &Filter{Mode: FilterAllow}, wantErr: field + ".list cannot be empty in allow mode"},
			{filter: &Filter{Mode: FilterBlock, List: []string{" "}}, wantErr: field + ".list[0]"},
		} {
			options := &Options{}
			if field == "resourceFilter" {
				options.ResourceFilter = tc.filter
			} else {
				options.PromptFilter = tc.filter
			}
			err := validateOptions("mcpServers[\"s\"].options", options)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("%s: err = %v, want it to mention %q", field, err, tc.wantErr)
			}
		}
	}
}
