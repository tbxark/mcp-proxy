package config

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"strings"
	"unicode"

	"github.com/tbxark/mcp-proxy/internal/redact"
)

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
	label := redact.ServerName(name)
	if strings.ContainsAny(name, serverNameForbiddenChars) {
		return fmt.Errorf("mcpServers[%q]: name is part of a URL route and cannot contain any of %q", label, serverNameForbiddenChars)
	}
	if path.Join("/", name) != "/"+name {
		return fmt.Errorf("mcpServers[%q]: name must be a clean relative path, without %q, %q, a leading %q, or empty segments", label, "..", ".", "/")
	}
	for _, r := range name {
		if unicode.IsSpace(r) {
			return fmt.Errorf("mcpServers[%q]: name is part of a URL route and cannot contain whitespace", label)
		}
		if unicode.IsControl(r) {
			return fmt.Errorf("mcpServers[%q]: name cannot contain control characters", label)
		}
	}
	return nil
}

// ServerRoute escapes a name for ServeMux, which unescapes each segment
// separately. Preserve literal percent signs and embedded slashes.
func ServerRoute(name string) string {
	parts := strings.Split(name, "/")
	for i, part := range parts {
		if unescaped, err := url.PathUnescape(part); err == nil {
			part = unescaped
		}
		if part == "." || part == ".." {
			// Keep encoded dots literal when path.Join cleans the prefix.
			parts[i] = strings.Repeat("%2E", len(part))
		} else {
			parts[i] = url.PathEscape(part)
		}
	}
	return strings.Join(parts, "/")
}

// IsLoopbackHostname reports whether host is a loopback name: "localhost", an
// address in 127.0.0.0/8, or ::1.
func IsLoopbackHostname(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
