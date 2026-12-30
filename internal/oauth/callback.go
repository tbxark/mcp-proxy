package oauth

import (
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"runtime"
	"sync/atomic"
	"time"
)

func startCallbackServer(addr, callbackPath, expectedState string, callbackChan chan<- url.Values) (*http.Server, error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}

	var received atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != callbackPath {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		query, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			http.Error(w, "Invalid OAuth query", http.StatusBadRequest)
			return
		}
		if query.Get("state") != expectedState {
			http.Error(w, "Invalid OAuth state", http.StatusBadRequest)
			return
		}
		if query.Get("code") == "" && query.Get("error") == "" {
			http.Error(w, "Missing authorization code or error", http.StatusBadRequest)
			return
		}
		// The receiver can consume the buffered result while the token
		// exchange is still running. A second callback must still fail.
		if !received.CompareAndSwap(false, true) {
			http.Error(w, "OAuth callback already received", http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write([]byte(`<html><body><h1>Authorization received</h1><p>You can close this window and return to the terminal.</p></body></html>`))
		callbackChan <- query
	})
	srv := &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		if err := srv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("OAuth callback server error", "err", err)
		}
	}()
	return srv, nil
}

func openBrowser(rawURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "linux":
		cmd = exec.Command("xdg-open", rawURL)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", rawURL)
	case "darwin":
		cmd = exec.Command("open", rawURL)
	default:
		slog.Warn("Open the authorization URL manually", "platform", runtime.GOOS)
		return
	}
	go func() {
		if err := cmd.Run(); err != nil {
			slog.Warn("Could not open browser automatically. Open the authorization URL manually", "err", err)
		}
	}()
}
