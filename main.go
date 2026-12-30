package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/tbxark/mcp-proxy/internal/config"
	"github.com/tbxark/mcp-proxy/internal/oauth"
	"github.com/tbxark/mcp-proxy/internal/proxy"
	"github.com/tbxark/mcp-proxy/internal/redact"
)

// BuildVersion is set by the release build via -X main.BuildVersion.
var BuildVersion = "dev"

func main() {
	os.Exit(run())
}

func run() int {
	var origins []string
	flag.Func("config-origin", "allowed HTTP(S) origin for remote config and redirects (repeatable)", func(origin string) error {
		origins = append(origins, origin)
		return nil
	})
	migrate := flag.String("migrate-oauth", "", "copy the named server's legacy credentials into this config's OAuth store")
	conf := flag.String("config", "config.json", "path to config file or a http(s) url")
	insecure := flag.Bool("insecure", false, "allow insecure HTTPS connections by skipping TLS certificate verification")
	expandEnv := flag.Bool("expand-env", true, "expand environment variables in config file")
	httpHeaders := flag.String("http-headers", "", "optional HTTP headers for config URL, format: 'Key1:Value1;Key2:Value2'")
	httpTimeout := flag.Int("http-timeout", 10, "HTTP timeout in seconds when fetching config from URL")
	authorize := flag.String("authorize", "", "run a one-time interactive OAuth authorization for the named mcpServers entry, then exit. Opens a browser; run this by hand, not from the daemon/service.")
	checkConfig := flag.Bool("check-config", false, "load and validate the config, then exit without starting the server")
	authStatus := flag.Bool("auth-status", false, "list every configured MCP server with its transport and authentication state, then exit. Reads cached OAuth token expiry without contacting downstream servers. A remote config URL is still fetched.")
	doctor := flag.Bool("doctor", false, "like -auth-status, but also connects to each remote server to confirm its credentials are accepted right now (may refresh an expired OAuth token via its refresh token; never opens a browser)")
	var logLevel slog.Level
	flag.TextVar(&logLevel, "log-level", slog.LevelInfo, "log level (debug, info, warn, error)")

	version := flag.Bool("version", false, "print version and exit")
	help := flag.Bool("help", false, "print help and exit")
	flag.Parse()
	if *help {
		flag.Usage()
		return 0
	}
	if *version {
		fmt.Println(BuildVersion)
		return 0
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel})))
	if *migrate != "" && (*checkConfig || *doctor || *authStatus || *authorize != "") {
		slog.Error("-migrate-oauth must be run separately from other commands")
		return 2
	}
	cfg, err := config.Load(*conf, config.LoadOptions{
		ExpandEnv:   *expandEnv,
		Insecure:    *insecure,
		HTTPHeaders: *httpHeaders,
		HTTPTimeout: time.Duration(*httpTimeout) * time.Second,
		Origins:     origins,
	})
	if err != nil {
		slog.Error("Failed to load config", "err", redact.Error(err))
		return 1
	}
	if *migrate != "" {
		if err := oauth.Migrate(cfg, *migrate); err != nil {
			slog.Error("Failed to migrate OAuth credentials", "server", redact.ServerName(*migrate), "err", err)
			return 1
		}
		fmt.Println("OAuth credentials copied. Verify with -doctor before removing legacy files.")
		return 0
	}
	if *authorize != "" {
		if err := proxy.Authorize(cfg, *authorize, BuildVersion); err != nil {
			slog.Error("Failed to authorize server", "server", redact.ServerName(*authorize), "err", redact.Error(err))
			return 1
		}
		return 0
	}
	if *authStatus || *doctor {
		if !proxy.Doctor(os.Stdout, cfg, *doctor, BuildVersion) {
			return 1
		}
		return 0
	}
	if *checkConfig {
		fmt.Printf("Config OK: %d MCP server(s) configured\n", len(cfg.Servers))
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := proxy.Serve(ctx, cfg); err != nil {
		slog.Error("Failed to start server", "err", redact.Error(err))
		return 1
	}
	return 0
}
