package config

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newConfProvider used to set Timeout on http.DefaultClient, leaking the
// -http-timeout flag onto every other user of the default client.
func TestNewConfProviderLeavesDefaultClientUntouched(t *testing.T) {
	timeout := http.DefaultClient.Timeout
	if _, err := newConfProvider("https://example.com/config.json", LoadOptions{HTTPTimeout: 10 * time.Second}); err != nil {
		t.Fatalf("new conf provider: %v", err)
	}
	if http.DefaultClient.Timeout != timeout {
		t.Fatalf("http.DefaultClient.Timeout = %v, want unchanged %v", http.DefaultClient.Timeout, timeout)
	}
}

func TestRemoteConfigRedirectAndErrorRedaction(t *testing.T) {
	t.Parallel()
	var sourceHits, destinationHits atomic.Int32
	dst := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		destinationHits.Add(1)
		if r.Header.Get("X-Key") != "" || r.Referer() != "" {
			t.Error("config credentials forwarded to another origin")
		}
		w.WriteHeader(http.StatusForbidden)
	}))
	defer dst.Close()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sourceHits.Add(1)
		if r.Header.Get("X-Key") != "local" {
			t.Error("original config request missing header")
		}
		http.Redirect(w, r, dst.URL, http.StatusFound)
	}))
	defer src.Close()
	source := src.URL + "/config.json?token=private"
	for _, origins := range [][]string{nil, {dst.URL}, {src.URL}, {src.URL, dst.URL + "/some-path"}} {
		_, err := Load(source, LoadOptions{ExpandEnv: true, HTTPHeaders: "X-Key:local", HTTPTimeout: 5 * time.Second, Origins: origins})
		if err == nil || strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "private") {
			t.Fatalf("expected safe refusal for origins %q, got %v", origins, err)
		}
	}
	if sourceHits.Load() != 2 || destinationHits.Load() != 0 {
		t.Fatalf("unexpected network access: source=%d destination=%d", sourceHits.Load(), destinationHits.Load())
	}
	_, err := Load(source, LoadOptions{ExpandEnv: true, HTTPHeaders: "X-Key:local", HTTPTimeout: 5 * time.Second, Origins: []string{src.URL, dst.URL}})
	if err == nil || !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "private") {
		t.Fatalf("expected redacted HTTP 403, got %v", err)
	}
}

func TestRemoteConfigSameOriginRedirect(t *testing.T) {
	t.Parallel()
	src := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		if r.Referer() != "" || r.Header.Get("X-Key") != "local" {
			t.Error("same-origin request must keep custom headers and omit the previous URL")
		}
		_, _ = w.Write([]byte(`{"mcpProxy":{"baseURL":"http://localhost:9090","addr":":9090","name":"proxy","version":"1"}}`))
	}))
	defer src.Close()
	if _, err := Load(src.URL+"/start?secret=private", LoadOptions{ExpandEnv: true, HTTPHeaders: "X-Key:local", HTTPTimeout: 5 * time.Second}); err != nil {
		t.Fatal(err)
	}
}
