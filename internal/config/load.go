package config

import (
	"errors"
	"fmt"
	"time"

	"github.com/go-sphere/confstore"
	"github.com/go-sphere/confstore/codec"
	"github.com/go-sphere/confstore/provider"
	"github.com/go-sphere/confstore/provider/file"
	httpconfig "github.com/go-sphere/confstore/provider/http"

	"github.com/tbxark/mcp-proxy/internal/redact"
)

// LoadOptions controls where and how the CLI reads configuration.
type LoadOptions struct {
	ExpandEnv   bool
	Insecure    bool
	HTTPHeaders string
	HTTPTimeout time.Duration
	Origins     []string
}

// Load reads the selected file or URL, applies defaults and validates all routes.
func Load(path string, opts LoadOptions) (*Config, error) {
	source, err := newConfProvider(path, opts)
	if err != nil {
		return nil, err
	}
	conf, err := confstore.Load[Config](source, codec.JsonCodec())
	if err != nil {
		// confstore includes the original URL in its own message, even
		// on HTTP status errors without a nested url.Error.
		if httpconfig.IsRemoteURL(path) {
			return nil, redact.SourceError(err, path)
		}
		return nil, err
	}

	if conf.Proxy == nil {
		return nil, errors.New("mcpProxy is required")
	}
	if conf.Proxy.Options == nil {
		conf.Proxy.Options = &Options{}
	}
	for name, clientConfig := range conf.Servers {
		if clientConfig == nil {
			return nil, fmt.Errorf("mcpServers[%q] cannot be null", redact.ServerName(name))
		}
		if clientConfig.OAuth != nil {
			scope, err := oauthScope(path, opts.ExpandEnv, name, clientConfig)
			if err != nil {
				return nil, err
			}
			clientConfig.OAuth.storageScope = scope
		}
		if clientConfig.Options == nil {
			clientConfig.Options = &Options{}
		}
		clientConfig.Options.inherit(conf.Proxy.Options)
	}

	if conf.Proxy.Type == "" {
		conf.Proxy.Type = ProxyStreamableHTTP
	}

	if err := validateConfig(conf); err != nil {
		return nil, err
	}
	return conf, nil
}

func newConfProvider(path string, opts LoadOptions) (provider.Provider, error) {
	var source provider.Provider
	switch {
	case httpconfig.IsRemoteURL(path):
		remote, err := remoteProvider(path, opts)
		if err != nil {
			return nil, err
		}
		source = remote
	case file.IsLocalPath(path):
		// file.WithExpandEnv expands the path. The wrapper below expands
		// placeholders inside the file, just like it does for HTTP responses.
		if opts.ExpandEnv {
			source = file.New(path, file.WithExpandEnv())
		} else {
			source = file.New(path)
		}
	default:
		return nil, errors.New("unsupported config path")
	}
	if opts.ExpandEnv {
		source = provider.NewExpandEnv(source)
	}
	return source, nil
}
