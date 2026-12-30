package proxy

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/mark3labs/mcp-go/client"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/oauth"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

const doctorLiveTimeout = 15 * time.Second

// doctorResult describes one configured MCP server's authentication state,
// as reported by the -doctor command.
type doctorResult struct {
	name      string
	transport string
	auth      string
	ok        bool
	status    string
	live      string
}

// Doctor reports authentication status for each downstream. Live checks
// can refresh cached tokens but never open a browser. It returns true if
// all enabled servers passed.
func Doctor(out io.Writer, cfg *config.Config, live bool, version string) bool {
	names := slices.Sorted(maps.Keys(cfg.Servers))
	results := make([]doctorResult, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		conf := cfg.Servers[name]
		results[i] = checkServerAuth(name, conf)
		if conf == nil {
			continue // checkServerAuth already reported the invalid configuration.
		}
		if !conf.Enabled() {
			results[i].status = "disabled (skipped)"
			results[i].ok = true
			continue
		}
		if !live || results[i].transport == string(config.TransportStdio) {
			continue
		}
		wg.Go(func() {
			label := redact.ServerName(name)
			slog.Info("doctor: checking live", "server", label)
			checkServerLive(&results[i], conf, version)
			slog.Info("doctor: checked live", "server", label, "result", results[i].live)
		})
	}
	wg.Wait()
	printDoctorReport(out, results, live)
	for _, result := range results {
		if !result.ok {
			return false
		}
	}
	return true
}

// checkServerAuth classifies a server's transport and auth mechanism and
// performs the local (no-network) validity check appropriate to it.
func checkServerAuth(name string, conf *config.Server) doctorResult {
	res := doctorResult{name: name}
	clientInfo, err := conf.ResolveTransport()
	if err != nil {
		res.transport, res.auth = "?", "?"
		res.status = fmt.Sprintf("invalid config: %v", err)
		return res
	}

	res.transport = string(clientInfo.TransportType)
	if clientInfo.TransportType == config.TransportStdio {
		res.auth = "none"
		res.ok = true
		res.status = "ok (local process, no auth)"
	} else {
		checkRemoteAuth(&res, name, clientInfo.OAuth, clientInfo.Headers)
	}
	return res
}

func checkRemoteAuth(res *doctorResult, name string, oauthConf *config.OAuth, headers map[string]string) {
	if oauthConf != nil {
		res.auth = "oauth"
		res.status, res.ok = oauth.New(name, oauthConf).Status()
		return
	}
	if len(headers) == 0 {
		res.auth = "none"
		res.ok = true
		res.status = "ok (no auth configured)"
		return
	}
	res.auth = "static header"
	checkStaticHeaders(res, headers)
}

// checkStaticHeaders flags headers whose value is empty once env vars have
// been expanded (confstore expands an unset ${VAR} to ""), which is the
// static-auth equivalent of an OAuth token being missing.
func checkStaticHeaders(res *doctorResult, headers map[string]string) {
	var empty []string
	for key, value := range headers {
		value = strings.TrimSpace(value)
		if value == "" || (strings.EqualFold(key, "Authorization") && strings.EqualFold(value, "Bearer")) {
			empty = append(empty, key)
		}
	}
	if len(empty) > 0 {
		slices.Sort(empty)
		res.ok = false
		res.status = fmt.Sprintf("MISSING (%s empty after env expansion; check the referenced env var is set)", strings.Join(empty, ", "))
		return
	}
	res.ok = true
	res.status = "ok (header value present)"
}

// checkServerLive attempts an actual Start+Initialize against the remote
// server, without ever falling back to interactive (browser-based)
// authorization - it only reports whether one would be needed.
func checkServerLive(res *doctorResult, conf *config.Server, version string) {
	mcpClient, err := newDownstream(res.name, conf)
	if err != nil {
		res.ok = false
		res.live = fmt.Sprintf("FAILED: %v", redact.Error(err))
		return
	}
	defer func() { _ = mcpClient.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), doctorLiveTimeout)
	defer cancel()

	if err := mcpClient.startTransport(ctx, mcpClient.client); err != nil {
		res.ok = false
		res.live = liveFailureMessage(redact.ServerName(res.name), err)
		return
	}

	if err := mcpClient.initializeCLI(ctx, "mcp-proxy-doctor", version); err != nil {
		res.ok = false
		res.live = liveFailureMessage(redact.ServerName(res.name), err)
		return
	}

	*res = checkServerAuth(res.name, conf)
	res.live = "ok (connected)"
}

func liveFailureMessage(name string, err error) string {
	if client.IsOAuthAuthorizationRequiredError(err) {
		return fmt.Sprintf("NOT AUTHORIZED (run: mcp-proxy -authorize %s -config <path>)", name)
	}
	// A transport failure embeds the downstream URL, which may carry a
	// credential in its query; the LIVE column is printed (and often pasted
	// into a report), so redact it like the daemon log does.
	return fmt.Sprintf("FAILED: %v", redact.Error(err))
}

func printDoctorReport(out io.Writer, results []doctorResult, live bool) {
	w := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
	if live {
		_, _ = fmt.Fprintln(w, "NAME\tTRANSPORT\tAUTH\tSTATUS\tLIVE")
	} else {
		_, _ = fmt.Fprintln(w, "NAME\tTRANSPORT\tAUTH\tSTATUS")
	}
	for _, res := range results {
		if live {
			liveStatus := res.live
			if liveStatus == "" {
				liveStatus = "skipped"
			}
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", redact.ServerName(res.name), res.transport, res.auth, res.status, liveStatus)
		} else {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", redact.ServerName(res.name), res.transport, res.auth, res.status)
		}
	}
	_ = w.Flush()
}
