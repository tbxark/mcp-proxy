package proxy

import (
	"log/slog"
	"net/url"
	"path"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tbxark/mcp-proxy/internal/config"
)

// toolFilterFunc builds the tool exposure predicate for one client.
//
// With no filter every tool is exposed. mode=allow exposes exactly the listed
// tools (validation requires a non-empty list) and mode=block hides the listed
// ones. An unrecognized mode cannot come from a validated config - it means
// the config.Options was built programmatically - so it fails closed, exposing
// nothing, with a warning.
func toolFilterFunc(name string, options *config.Options) func(string) bool {
	if options == nil {
		return func(string) bool { return true }
	}
	filter := catalogFilterFunc(name, "toolFilter", "tool", options.ToolFilter)
	return func(toolName string) bool { return filter(toolName) }
}

// resourceFilterFunc matches each resource, template or skill by its URI
// (uriTemplate for a template) and name.
func resourceFilterFunc(name string, options *config.Options) func(...string) bool {
	if options == nil {
		return func(...string) bool { return true }
	}
	return catalogFilterFunc(name, "resourceFilter", "resource", options.ResourceFilter)
}

// promptFilterFunc builds the prompt exposure predicate, keyed by prompt name.
func promptFilterFunc(name string, options *config.Options) func(...string) bool {
	if options == nil {
		return func(...string) bool { return true }
	}
	return catalogFilterFunc(name, "promptFilter", "prompt", options.PromptFilter)
}

// catalogFilterFunc builds an allow/block predicate over one kind of catalog
// entry. An entry passes in allow mode when any of its keys is listed, and is
// hidden in block mode when any of its keys is listed. mode=allow with an
// empty list is rejected by validation. An unrecognized mode cannot come from
// a validated config - it means the config.Options was built programmatically - so
// it fails closed, exposing nothing, with a warning.
func catalogFilterFunc(name, field, kind string, filter *config.Filter) func(...string) bool {
	if filter == nil {
		return func(...string) bool { return true }
	}
	filterSet := make(map[string]struct{}, len(filter.List))
	for _, entry := range filter.List {
		filterSet[entry] = struct{}{}
	}
	listed := func(keys []string) bool {
		for _, key := range keys {
			if _, ok := filterSet[key]; ok {
				return true
			}
		}
		return false
	}
	switch mode := config.FilterMode(strings.ToLower(string(filter.Mode))); mode {
	case config.FilterAllow:
		return func(keys ...string) bool {
			inList := listed(keys)
			if !inList {
				slog.Debug("Ignoring "+kind+" not in allow list", "client", name, "keys", keys)
			}
			return inList
		}
	case config.FilterBlock:
		return func(keys ...string) bool {
			inList := listed(keys)
			if inList {
				slog.Debug("Ignoring "+kind+" in block list", "client", name, "keys", keys)
			}
			return !inList
		}
	default:
		slog.Warn("Unknown "+field+" mode, hiding all "+kind+"s", "client", name, "mode", mode)
		return func(...string) bool { return false }
	}
}

// skills/get can address an unlisted skill. The SDK requires its name
// to match the final directory of the SKILL.md URI, which can be the host
// (skill://demo/SKILL.md) or a path segment (skill://team/demo/SKILL.md).
func (c *downstream) skillRequestAllowed(uri string) bool {
	if c.conf.Options == nil || c.conf.Options.ResourceFilter == nil {
		return true
	}
	u, err := url.Parse(uri)
	if err != nil || !strings.HasSuffix(u.Path, "/SKILL.md") {
		return false
	}
	name := u.Host
	if dir := path.Dir(u.Path); dir != "/" {
		name = path.Base(dir)
	}
	return c.resourceFilter(uri, name) && c.resourceReadAllowed(uri)
}

// A skill is one catalog entry. If the manifest references a blocked file,
// hide the whole entry to preserve the integrity of the manifest.
func (c *downstream) skillVisible(skill mcp.Skill) bool {
	if !c.resourceFilter(skill.URI, skill.Name()) || !c.resourceReadAllowed(skill.URI) {
		return false
	}
	for _, file := range skill.Resources.Files {
		if file.URI != skill.URI && !c.resourceReadAllowed(file.URI) {
			return false
		}
	}
	return true
}

// resourceReadAllowed reports whether a concrete URI may be read. Listed
// resources are filtered at registration, but mcp-go routes a read of a URI
// that is not registered to the first resource template that matches it, so a
// URI hidden by a block list could still be served through an exposed
// template. In block mode the URI is therefore checked again here, against the
// listed URIs and the URIs of resources that were hidden by name, after
// normalization (see normalizeResourceURI). Allow mode needs no check: a read
// can only reach a resource or template that was explicitly allowed.
func (c *downstream) resourceReadAllowed(uri string) bool {
	c.blockedMu.RLock()
	defer c.blockedMu.RUnlock()
	if c.blockedURIs == nil {
		return true
	}
	_, blocked := c.blockedURIs[normalizeResourceURI(uri)]
	return !blocked
}

// setBlockedURIs records the normalized URIs a block-mode resourceFilter
// hides: the listed entries plus hidden resources' URIs. It is a no-op without
// a block-mode filter.
func (c *downstream) setBlockedURIs(hidden []string) {
	if c.conf.Options == nil || c.conf.Options.ResourceFilter == nil ||
		config.FilterMode(strings.ToLower(string(c.conf.Options.ResourceFilter.Mode))) != config.FilterBlock {
		return
	}
	blocked := make(map[string]struct{}, len(c.conf.Options.ResourceFilter.List)+len(hidden))
	for _, uri := range c.conf.Options.ResourceFilter.List {
		blocked[normalizeResourceURI(uri)] = struct{}{}
	}
	for _, uri := range hidden {
		blocked[normalizeResourceURI(uri)] = struct{}{}
	}
	c.blockedMu.Lock()
	c.blockedURIs = blocked
	c.blockedMu.Unlock()
}

// normalizeResourceURI gives equivalent spellings of a URI one form, so a
// block list cannot be sidestepped by "test://echo/%73ecret" or
// "TEST://Host/secret": the fragment is dropped, scheme and host are
// lower-cased, percent-encoded unreserved characters are decoded and other
// percent-encodings are upper-cased (RFC 3986 section 6.2.2). The path keeps
// its case, since it is case-sensitive.
func normalizeResourceURI(raw string) string {
	// Decoding can form a new escape ("%7%30" becomes "%70"), so repeat until
	// the form is stable. Each pass shortens the string or leaves it unchanged.
	for {
		normalized := normalizeResourceURIOnce(raw)
		if normalized == raw {
			return normalized
		}
		raw = normalized
	}
}

func normalizeResourceURIOnce(raw string) string {
	raw, _, _ = strings.Cut(raw, "#")
	var b strings.Builder
	b.Grow(len(raw))
	for i := 0; i < len(raw); i++ {
		if raw[i] == '%' && i+2 < len(raw) && isHexDigit(raw[i+1]) && isHexDigit(raw[i+2]) {
			decoded := unhex(raw[i+1])<<4 | unhex(raw[i+2])
			if isUnreserved(decoded) {
				b.WriteByte(decoded)
			} else {
				b.WriteByte('%')
				b.WriteString(strings.ToUpper(raw[i+1 : i+3]))
			}
			i += 2
			continue
		}
		b.WriteByte(raw[i])
	}
	uri := b.String()
	scheme, rest, ok := strings.Cut(uri, ":")
	if !ok || scheme == "" || strings.ContainsAny(scheme, "/?") {
		return uri
	}
	scheme = strings.ToLower(scheme)
	if authority, ok := strings.CutPrefix(rest, "//"); ok {
		end := strings.IndexAny(authority, "/?")
		if end < 0 {
			end = len(authority)
		}
		return scheme + "://" + strings.ToLower(authority[:end]) + authority[end:]
	}
	return scheme + ":" + rest
}

func isHexDigit(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F'
}

func unhex(c byte) byte {
	switch {
	case '0' <= c && c <= '9':
		return c - '0'
	case 'a' <= c && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

func isUnreserved(c byte) bool {
	return 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~'
}
