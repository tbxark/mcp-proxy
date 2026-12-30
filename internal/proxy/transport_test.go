package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/tbxark/mcp-proxy/internal/config"
)

func TestMCPHTTPClientRequestsUncompressedResponses(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get(acceptEncodingHeader); got != "identity" {
			http.Error(w, "expected Accept-Encoding: identity, got "+got, http.StatusBadRequest)
			return
		}
		if got := r.Header.Get("X-Test"); got != "value" {
			http.Error(w, "expected X-Test header, got "+got, http.StatusBadRequest)
			return
		}

		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if request.Method != string(mcp.MethodInitialize) {
			w.WriteHeader(http.StatusAccepted)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      request.ID,
			"result": map[string]any{
				"protocolVersion": mcp.LATEST_PROTOCOL_VERSION,
				"capabilities":    map[string]any{},
				"serverInfo": map[string]string{
					"name":    "test",
					"version": "test",
				},
			},
		})
	}))
	defer server.Close()

	configuredHeaders := map[string]string{
		"accept-encoding": "gzip",
		"X-Test":          "value",
	}
	mcpClient, err := newDownstream("test", &config.Server{
		TransportType: config.TransportStreamableHTTP,
		URL:           server.URL,
		Headers:       configuredHeaders,
	})
	if err != nil {
		t.Fatalf("newDownstream: %v", err)
	}
	defer func() { _ = mcpClient.Close() }()

	ctx := t.Context()
	if err := mcpClient.client.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	request := mcp.InitializeRequest{}
	request.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "test"}
	if _, err := mcpClient.client.Initialize(ctx, request); err != nil {
		t.Fatalf("Initialize: %v", err)
	}

	if got := configuredHeaders["accept-encoding"]; got != "gzip" {
		t.Fatalf("configured headers were mutated: got %q", got)
	}
}

func TestSSEStartBoundsSilentResponseHeaders(t *testing.T) {
	t.Parallel()
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(remote.Close)
	c, err := newDownstream("test", &config.Server{TransportType: config.TransportSSE, URL: remote.URL, Timeout: config.Duration(200 * time.Millisecond)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	err = c.addToMCPServer(ctx, mcp.Implementation{Name: "test"}, newProxyServerForTest(t))
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("SSE startup must respect timeout before parent expires: %v, parent %v", err, ctx.Err())
	}
}

// The timeout used to be parsed but never applied to sse clients.
func TestSSEConfigCarriesTimeout(t *testing.T) {
	t.Parallel()

	conf := &config.Server{
		TransportType: config.TransportSSE,
		URL:           "https://example.com/sse",
		Timeout:       config.Duration(7 * time.Second),
	}
	parsed, err := conf.ResolveTransport()
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if parsed.TransportType != config.TransportSSE {
		t.Fatalf("transport = %q, want SSE", parsed.TransportType)
	}
	if time.Duration(parsed.Timeout) != 7*time.Second {
		t.Errorf("sse timeout = %v, want 7s", time.Duration(parsed.Timeout))
	}
	if got := len(sseClientOptions(&parsed)); got != 2 {
		t.Errorf("sse client options = %d, want 2 (headers and timeout)", got)
	}
}
