package config

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tbxark/mcp-proxy/internal/redact"
)

const DefaultOAuthRedirectURI = "http://localhost:8090/oauth/callback"

// RedirectURL returns the redirect URI of an oauth block, or the default.
func (conf *OAuth) RedirectURL() string {
	if conf.RedirectURI == "" {
		return DefaultOAuthRedirectURI
	}
	return conf.RedirectURI
}

// ParseRedirectURI returns the callback path of the redirect URI and its
// host:port. By default the callback listener binds to that host:port, so the
// URI has to be an http loopback URL with an explicit port. With behindProxy
// (oauth.callbackListen is set) the listener binds elsewhere and the URI is
// only where the provider sends the browser: https on any host is allowed as
// well, and the port is optional.
func ParseRedirectURI(redirectURI string, behindProxy bool) (path string, addr string, err error) {
	// Echo a redacted form: this error is printed and logged, and the URI could
	// carry a credential in its userinfo or query. A URL that does not parse is
	// replaced entirely, since its raw text cannot be redacted reliably.
	display := redact.URL(redirectURI)
	u, err := url.Parse(redirectURI)
	if err != nil {
		return "", "", fmt.Errorf("invalid redirect URI %q", display)
	}
	schemes := "http"
	if behindProxy {
		schemes = "http or https"
	}
	if u.Scheme != "http" && (u.Scheme != "https" || !behindProxy) {
		return "", "", fmt.Errorf("redirect URI %q must use %s", display, schemes)
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", "", fmt.Errorf("redirect URI %q cannot contain user info, query, or fragment", display)
	}
	hostname := u.Hostname()
	if hostname == "" {
		return "", "", fmt.Errorf("redirect URI %q must include a host", display)
	}
	if u.Scheme == "http" && !IsLoopbackHostname(hostname) {
		if behindProxy {
			// The authorization code travels to this URL, so off loopback
			// it has to be encrypted.
			return "", "", fmt.Errorf("redirect URI %q must use https unless its host is localhost or a loopback IP", display)
		}
		return "", "", fmt.Errorf("redirect URI %q must use localhost or a loopback IP", display)
	}
	port := u.Port()
	if port == "" && !behindProxy {
		return "", "", fmt.Errorf("redirect URI %q must include an explicit port", display)
	}
	if port != "" {
		portNumber, err := strconv.Atoi(port)
		if err != nil || portNumber < 1 || portNumber > 65535 {
			return "", "", fmt.Errorf("redirect URI %q contains an invalid port", display)
		}
	}
	if u.Path == "" || u.Path == "/" {
		return "", "", fmt.Errorf("redirect URI %q must include a callback path", display)
	}
	return u.Path, net.JoinHostPort(hostname, port), nil
}

// ParseCallbackListen validates oauth.callbackListen and returns the address
// the callback listener binds to. Like the default address it has to be
// loopback: the listener never binds to a public interface.
func ParseCallbackListen(callbackListen string) (addr string, err error) {
	host, port, err := net.SplitHostPort(callbackListen)
	if err != nil {
		return "", errors.New("callback listen address must be host:port")
	}
	if !IsLoopbackHostname(host) {
		return "", errors.New("callback listen address must use localhost or a loopback IP")
	}
	portNumber, err := strconv.Atoi(port)
	if err != nil || portNumber < 1 || portNumber > 65535 {
		return "", errors.New("callback listen address contains an invalid port")
	}
	return net.JoinHostPort(host, strconv.Itoa(portNumber)), nil
}

// StorageScope identifies the configuration source and OAuth destination.
// A blank scope denotes a legacy credential identified only by server name.
func (c *OAuth) StorageScope() string { return c.storageScope }

func oauthScope(source string, expandEnv bool, name string, server *Server) (string, error) {
	u, err := url.Parse(source)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		if expandEnv {
			source = os.ExpandEnv(source)
		}
		if u, err := url.Parse(source); err == nil && u.Scheme == "file" && (u.Host == "" || strings.EqualFold(u.Host, "localhost")) && u.Path != "" {
			source = filepath.FromSlash(u.Path)
		}
		source, err = filepath.Abs(source)
		if err != nil {
			return "", fmt.Errorf("resolve OAuth config source: %w", err)
		}
	}
	// Include the full endpoint and issuer override. Swapping either in
	// place must not redirect an existing credential to a different server.
	identity, err := json.Marshal([]string{source, name, server.URL, server.OAuth.ClientID, server.OAuth.AuthServerMetadataURL})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(identity)), nil
}
