// Package redact removes credentials from route names, URLs and diagnostic errors.
package redact

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// ServerName hides route segments that may contain bearer credentials.
func ServerName(name string) string {
	first, _, nested := strings.Cut(name, "/")
	if i := strings.Index(strings.ToLower(first), "%2f"); i >= 0 {
		return first[:i] + "/[redacted]"
	}
	if nested {
		return first + "/[redacted]"
	}
	return name
}

// redactedError keeps the original error reachable through Unwrap while
// exposing a message with URL secrets removed.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }

func (e *redactedError) Unwrap() error { return e.err }

// redactedURLPlaceholder stands in for a URL that could not be parsed. Raw
// text cannot be redacted reliably in that case: net/url hands back a string
// truncated at the first '#' (so a credential can look like the host or a
// port), and there is no way to tell a port from a truncated password. The
// only safe option is to not echo the input at all.
const redactedURLPlaceholder = "<redacted-url>"

// URL returns a display form of raw with userinfo, query, and
// fragment removed. A string that does not parse as a URL is replaced entirely
// by redactedURLPlaceholder, because no part of it can be trusted.
func URL(raw string) string {
	if raw == "" {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return redactedURLPlaceholder
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

// Error removes userinfo, query, and fragment values from any
// *url.Error in the chain. A downstream credential may be configured in the
// URL query (docs/CONFIGURATION.md documents that form), and Go's url.Error
// embeds the whole URL in its message while redacting only the userinfo
// password - so without this the proxy's own downstream secret would reach
// callers through a JSON-RPC error and the daemon log. errors.As still finds
// the wrapped transport.Error, so failure classification is unaffected.
func Error(err error) error {
	if err == nil {
		return nil
	}
	urlErr, ok := errors.AsType[*url.Error](err)
	if !ok || urlErr.Err == nil {
		return err
	}
	safe := URL(urlErr.URL)
	if safe == urlErr.URL {
		// Nothing to redact (no userinfo, query, or fragment).
		return err
	}
	if safe == redactedURLPlaceholder {
		// The URL did not parse. Its raw text can also have contaminated the
		// reason - net/url reports a truncated credential as a port - so drop
		// the reason as well rather than half-redact the message.
		return &redactedError{msg: fmt.Sprintf("%s %s", urlErr.Op, redactedURLPlaceholder), err: err}
	}
	// Replace the RENDERED form of the url.Error, not the raw URL: url.Error
	// renders its URL with %q, so a credential containing a quote or backslash
	// does not appear verbatim in the message and a raw-URL replacement would
	// silently leave it in place.
	rawRendered := urlErr.Error()
	redactedRendered := (&url.Error{Op: urlErr.Op, URL: safe, Err: urlErr.Err}).Error()
	original := err.Error()
	message := strings.ReplaceAll(original, rawRendered, redactedRendered)
	if message == original {
		// The wrapper did not render the url.Error verbatim; fall back to the
		// raw URL, which covers the remaining shapes.
		message = strings.ReplaceAll(original, urlErr.URL, safe)
	}
	return &redactedError{msg: message, err: err}
}

// SourceError also masks a literal configuration URL in provider errors
// that do not wrap a *url.Error.
func SourceError(err error, source string) error {
	msg := strings.ReplaceAll(Error(err).Error(), source, URL(source))
	return &redactedError{msg: msg, err: err}
}
