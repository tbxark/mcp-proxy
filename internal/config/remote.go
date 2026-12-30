package config

import (
	"crypto/tls"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-sphere/confstore/provider"
	httpconfig "github.com/go-sphere/confstore/provider/http"
)

func configOrigin(u *url.URL) string {
	return u.Scheme + "://" + strings.ToLower(u.Host)
}

// A remote configuration can execute local commands. Only the supplied
// origin is trusted by default. An explicit list replaces that default.
func trustedOrigins(source string, origins []string) (map[string]bool, error) {
	u, err := url.Parse(source)
	if err != nil || u.Hostname() == "" {
		return nil, errors.New("invalid remote config URL")
	}
	if len(origins) == 0 {
		return map[string]bool{configOrigin(u): true}, nil
	}
	allowed := make(map[string]bool, len(origins))
	for _, origin := range origins {
		o, err := url.Parse(origin)
		if err != nil || (o.Scheme != "http" && o.Scheme != "https") || o.Hostname() == "" ||
			o.User != nil || strings.ContainsAny(origin, "*?#") || (o.Path != "" && o.Path != "/") {
			return nil, errors.New("-config-origin requires an HTTP(S) origin without credentials, path, query or fragment")
		}
		allowed[configOrigin(o)] = true
	}
	if !allowed[configOrigin(u)] {
		return nil, errors.New("remote config source is outside the allowed origins")
	}
	return allowed, nil
}

// remoteProvider uses a private client so flags for config downloads
// never alter http.DefaultClient or downstream MCP connections.
func remoteProvider(path string, opts LoadOptions) (provider.Provider, error) {
	allowed, err := trustedOrigins(path, opts.Origins)
	if err != nil {
		return nil, err
	}

	headers := make(http.Header)
	for pair := range strings.SplitSeq(opts.HTTPHeaders, ";") {
		key, value, ok := strings.Cut(pair, ":")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		if ok && key != "" && value != "" {
			headers.Add(key, value)
		}
	}
	client := &http.Client{Timeout: max(0, opts.HTTPTimeout)}
	if opts.Insecure {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
		client.Transport = transport
	}
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		origin := configOrigin(req.URL)
		if !allowed[origin] {
			return errors.New("config redirect is outside the allowed origins")
		}
		// A config URL may contain credentials. Send custom headers only
		// to the original origin, even if another one is explicitly trusted.
		req.Header.Del("Referer")
		if origin != configOrigin(via[0].URL) {
			for key := range headers {
				req.Header.Del(key)
			}
		}
		return nil
	}
	return httpconfig.New(path, httpconfig.WithClient(client), httpconfig.WithHeaders(headers)), nil
}
