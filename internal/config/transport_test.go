package config

import (
	"strings"
	"testing"
	"time"
)

func TestServerResolveTransport(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		config  *Server
		wantErr string
		want    Transport
	}{
		{name: "infer stdio", config: &Server{Command: "server"}, want: TransportStdio},
		{name: "infer streamable", config: &Server{URL: "https://example.com/mcp"}, want: TransportStreamableHTTP},
		{name: "explicit sse", config: &Server{TransportType: TransportSSE, URL: "https://example.com/sse"}, want: TransportSSE},
		{name: "explicit streamable", config: &Server{TransportType: TransportStreamableHTTP, URL: "https://example.com/mcp"}, want: TransportStreamableHTTP},
		{name: "null", config: nil, wantErr: "server config is null"},
		{name: "ambiguous", config: &Server{Command: "server", URL: "https://example.com"}, wantErr: "mutually exclusive"},
		{name: "missing endpoint", config: &Server{}, wantErr: "command or url is required"},
		{name: "unknown transport", config: &Server{TransportType: "websocket", URL: "https://example.com"}, wantErr: "unsupported transportType"},
		{name: "stdio missing command", config: &Server{TransportType: TransportStdio}, wantErr: "command is required"},
		{name: "oauth on stdio", config: &Server{Command: "server", OAuth: &OAuth{}}, wantErr: "oauth is not supported"},
		{name: "negative timeout", config: &Server{TransportType: TransportStreamableHTTP, URL: "https://example.com", Timeout: -1}, wantErr: "timeout cannot be negative"},
		{name: "negative stdio timeout", config: &Server{Command: "server", Timeout: -1}, wantErr: "timeout cannot be negative"},
		{name: "stdio keeps timeout", config: &Server{Command: "server", Timeout: Duration(30 * time.Second)}, want: TransportStdio},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var original Transport
			if tt.config != nil {
				original = tt.config.TransportType
			}
			got, err := tt.config.ResolveTransport()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want substring %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse config: %v", err)
			}
			if got.TransportType != tt.want {
				t.Errorf("transport = %q, want %q", got.TransportType, tt.want)
			}
			if got.Timeout != tt.config.Timeout {
				t.Errorf("Timeout = %v, want %v", got.Timeout, tt.config.Timeout)
			}
			if tt.config.TransportType != original {
				t.Error("resolving the transport modified the input")
			}
		})
	}
}
