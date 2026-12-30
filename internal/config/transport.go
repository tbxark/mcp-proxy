package config

import (
	"errors"
	"fmt"
)

type Transport string

const (
	TransportStdio          Transport = "stdio"
	TransportSSE            Transport = "sse"
	TransportStreamableHTTP Transport = "streamable-http"
)

type ProxyType string

const (
	ProxySSE            ProxyType = "sse"
	ProxyStreamableHTTP ProxyType = "streamable-http"
)

// ResolveTransport returns a shallow copy with an explicit transport type.
// Keep the original fields untouched for callers that use the JSON form.
func (s *Server) ResolveTransport() (Server, error) {
	if s == nil {
		return Server{}, errors.New("server config is null")
	}
	if s.Command != "" && s.URL != "" {
		return Server{}, errors.New("command and url are mutually exclusive")
	}

	resolved := *s
	if resolved.TransportType == "" {
		switch {
		case s.Command != "":
			resolved.TransportType = TransportStdio
		case s.URL != "":
			resolved.TransportType = TransportStreamableHTTP
		default:
			return Server{}, errors.New("command or url is required")
		}
	}

	switch resolved.TransportType {
	case TransportStdio:
		if s.Command == "" {
			return Server{}, errors.New("command is required for stdio transport")
		}
		if s.OAuth != nil {
			return Server{}, errors.New("oauth is not supported for stdio transport")
		}
	case TransportSSE, TransportStreamableHTTP:
		if s.URL == "" {
			return Server{}, fmt.Errorf("url is required for %s transport", resolved.TransportType)
		}
	default:
		return Server{}, fmt.Errorf("unsupported transportType %q", resolved.TransportType)
	}
	if err := validateDuration("timeout", s.Timeout); err != nil {
		return Server{}, err
	}
	return resolved, nil
}
