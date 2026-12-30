package proxy

import (
	"crypto/subtle"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/tbxark/mcp-proxy/internal/config"
)

type middleware func(http.Handler) http.Handler

// chainMiddleware wraps h so that middlewares run in the order given: the
// first one is outermost and sees every request, including those the ones
// after it reject or panic on.
func chainMiddleware(h http.Handler, middlewares ...middleware) http.Handler {
	for _, middleware := range slices.Backward(middlewares) {
		h = middleware(h)
	}
	return h
}

const bearerPrefix = "Bearer "

// bearerToken extracts the credentials from an Authorization header. RFC 7235
// makes the scheme name case-insensitive, so "bearer" is as valid as "Bearer".
// A bare token with no scheme is also accepted.
func bearerToken(header string) string {
	header = strings.TrimSpace(header)
	if len(header) >= len(bearerPrefix) && strings.EqualFold(header[:len(bearerPrefix)], bearerPrefix) {
		header = header[len(bearerPrefix):]
	}
	return strings.TrimSpace(header)
}

// tokenAllowed compares against every configured token in constant time, so
// response timing cannot be used to recover a valid one.
func tokenAllowed(tokens []string, candidate string) bool {
	if candidate == "" {
		return false
	}
	allowed := false
	for _, token := range tokens {
		if subtle.ConstantTimeCompare([]byte(token), []byte(candidate)) == 1 {
			allowed = true
		}
	}
	return allowed
}

// newAuthMiddleware is only attached when at least one token is configured.
func newAuthMiddleware(tokens []string) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !tokenAllowed(tokens, bearerToken(r.Header.Get("Authorization"))) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// hostGuardMiddleware is the DNS-rebinding protection for the MCP routes,
// replacing the loopback-only guard mcp-go ships (disabled in newRoute)
// with one that also accepts the public host the proxy serves under.
//
// The guard only applies when the connection arrived on a loopback interface -
// a request that came in over a public interface already proves the client
// reached the right address. On loopback the Host header's hostname must be a
// loopback name itself (localhost, 127.0.0.0/8, ::1) or match allowedHost, the
// hostname of mcpProxy.baseURL, so a same-host reverse proxy can forward its
// public Host to a loopback listener.
func hostGuardMiddleware(allowedHost string) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			localAddr, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
			if localAddr == nil || !isLoopbackAddr(localAddr) {
				next.ServeHTTP(w, r)
				return
			}
			host := r.Host
			if h, _, err := net.SplitHostPort(host); err == nil {
				host = h
			}
			host = strings.TrimPrefix(strings.TrimSuffix(host, "]"), "[")
			if config.IsLoopbackHostname(host) || strings.EqualFold(host, allowedHost) {
				next.ServeHTTP(w, r)
				return
			}
			http.Error(w, "Forbidden: invalid Host header", http.StatusForbidden)
		})
	}
}

// isLoopbackAddr reports whether addr names a loopback interface.
func isLoopbackAddr(addr net.Addr) bool {
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return tcp.IP.IsLoopback()
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func loggerMiddleware(prefix string) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			slog.Info("Request", "client", prefix, "method", r.Method)
			next.ServeHTTP(w, r)
		})
	}
}

func recoverMiddleware(prefix string) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if err := recover(); err != nil {
					slog.Error("Recovered from panic", "client", prefix, "err", err)
					http.Error(w, "Internal Server Error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// healthHandler returns an unauthenticated handler for liveness/readiness
// probes. It responds to GET with a small JSON status document and to HEAD with
// an empty body, so it can be used by Docker, reverse proxies, and monitoring
// without speaking MCP or providing the proxy auth token.
//
// A nil readiness func makes the handler report OK as soon as the process
// serves requests (liveness). The readiness endpoint passes one that reports
// 503 while clients are still mounting their routes, and again whenever a
// downstream connection that used to work has broken, so a load balancer can
// route around a proxy whose backends are gone.
func healthHandler(cfg *config.Config, readiness func() readinessReport) http.HandlerFunc {
	type healthResponse struct {
		Name        string   `json:"name"`
		ServerCount int      `json:"serverCount"`
		Status      string   `json:"status"`
		Unhealthy   []string `json:"unhealthy,omitempty"`
		Version     string   `json:"version"`
	}
	enabled := 0
	for _, clientConfig := range cfg.Servers {
		if clientConfig.Enabled() {
			enabled++
		}
	}
	body := healthResponse{
		Name:        cfg.Proxy.Name,
		ServerCount: enabled,
		Status:      "ok",
		Version:     cfg.Proxy.Version,
	}
	return func(w http.ResponseWriter, r *http.Request) {
		code, resp := http.StatusOK, body
		if readiness != nil {
			report := readiness()
			switch {
			case !report.started:
				code, resp.Status = http.StatusServiceUnavailable, "initializing"
			case len(report.unhealthy) > 0:
				code, resp.Status, resp.Unhealthy = http.StatusServiceUnavailable, "degraded", report.unhealthy
			case report.mounted == 0 && enabled > 0:
				// Nothing to name as broken, but every MCP route 404s, so this
				// proxy must not stay in a load balancer's rotation.
				code, resp.Status = http.StatusServiceUnavailable, "unavailable"
			}
		}
		// Registered under a "GET" pattern, so ServeMux answers 405 (with Allow)
		// for every other method before this runs. GET patterns match HEAD too.
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(resp)
		case http.MethodHead:
			w.WriteHeader(code)
		}
	}
}

// readinessReport is what /_readyz asks the running proxy about its clients.
type readinessReport struct {
	// started is false until every client has finished connecting, or the
	// startup grace period has expired.
	started bool
	// mounted counts the clients that connected at least once, and so have a
	// route. Zero means the proxy has nothing to serve at all.
	mounted int
	// unhealthy names the clients that connected and later failed their
	// keepalive ping.
	unhealthy []string
}
