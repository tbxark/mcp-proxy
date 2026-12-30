# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

A Go MCP proxy that aggregates multiple downstream MCP servers behind one HTTP entrypoint. Each configured downstream server is exposed at its own route (`<baseURL path>/<serverName>/`) via SSE or streamable HTTP.

## Commands

```bash
make build                      # CGO_ENABLED=0 build into ./build/ with version ldflags
make vet                        # check the proxy and both fixture programs
make test                       # run all unit and end-to-end tests
go test -short ./... ./testdata/oauth-server  # unit tests only
go test -run TestSessionLost ./internal/proxy  # run one package test
go test -count=1 -run OAuth ./test/e2e  # real OAuth CLI and daemon over loopback
make format                     # format and lint, then run make vet and make test
./build/mcp-proxy --config config.json          # run the server
./build/mcp-proxy -check-config --config ...    # validate config and exit
```

`make format` expects `golangci-lint` and `nilaway` to be installed. Run it (or at least `go vet` + tests) before considering a change done.

## Architecture

The root stays an executable so `go install github.com/tbxark/mcp-proxy@latest`,
`go build .` and the `main.BuildVersion` linker flag keep working.
The production packages live under `internal/`.

- `main.go` parses flags, selects a command, handles process signals and sets the exit code.
- `config` reads local files and HTTP(S) URLs with `confstore`. It applies defaults, validates routes and calculates the storage scope of each OAuth server. A server inherits omitted options from `mcpProxy.options`. An explicit empty `authTokens` list clears the inherited credentials. Durations use strings such as `"30s"`. `config/testdata/full.json` exercises the JSON format.
- `redact` removes secrets from URLs, route labels and errors while preserving error chains.
- `oauth` handles client registration, the browser callback, token storage and migration. Tokens and client records share a per-destination directory under the user config directory (`~/.config/mcp-proxy/oauth/v2/<scope>/` on Linux). Keep login state in `Credentials` so preparing a replacement cannot change what a running daemon reads.
- `proxy` owns the listener, per-route handlers, downstream transports and diagnostics. `daemon.go` and `startup.go` coordinate startup and shutdown. `http.go` contains middleware and the probe handlers. `server.go` constructs the upstream MCP handlers. `client.go` owns connection lifetime. `transport.go` handles startup and negotiation. `session.go` and `forward.go` handle recovery and forwarding. `catalog.go`, `subscription.go` and `filter.go` control which tools, prompts and resources are visible. `health.go` probes live clients.
- `proxy/authorize.go` runs interactive authorization. `proxy/doctor.go` implements `-auth-status` and `-doctor`. Live checks may refresh tokens and never open a browser.
- `testutil` isolates the user home for tests that write to the OS config directory. Keep production packages independent of this helper.

## Runtime invariants

- Keep `Accept-Encoding: identity` in `mcpHTTPHeaders` in `transport.go`. Some downstream servers send compressed data that reaches the MCP decoder unprocessed.
- On loopback connections, `hostGuardMiddleware` accepts loopback Host values and the public hostname from `mcpProxy.baseURL`. This permits a reverse proxy on the same host. Keep recovery outside all other middleware and logging outside bearer authentication.
- `/_healthz` and `/_readyz` are unauthenticated. Readiness waits for initial connections up to `startupGracePeriod`. After that, a proxy with enabled routes but none mounted reports `unavailable`. A previously healthy route reports `degraded` after `pingFailureThreshold` consecutive failures. Losing a session is definitive and requires no further missed probes.
- Reserve the listener before creating subprocesses. A fatal `panicIfInvalid` failure cancels all retries. Join startup workers before closing mounted clients. Each worker closes its failed attempts.
- With `autoReconnect`, retry startup at `reconnectInterval` (default 15s). After a successful connection, `pingInterval` controls recovery. A request for interactive OAuth ends startup retries until the operator runs `-authorize` and restarts the daemon.
- For stateful Streamable HTTP, retry a forwarded request once only if the connection had a session, the SDK returned `ErrSessionTerminated` for this request and `autoReconnect` is enabled. An empty session ID alone cannot prove rejection. Give retired transports time to finish pending requests.
- Keep the transport identity check under `connectMu` so a failed probe and multiple requests rebuild a lost session once. Discover tools before publishing a replacement. Optional prompt and resource listings can fail independently.
- Register notifications before `Start`, even on stdio. Coalesce changes by section and transport. Modern connections subscribe through `subscriptions/listen` with independent retries and refresh on renewed acknowledgement. Stdio and legacy SSE can receive notifications directly. Legacy Streamable HTTP requires an in-flight response stream. Request deadlines must leave subscriptions open.
- Modern tools and prompts pass `input_required` through without storing state. Advertise only the current caller's input capabilities. Keep bounded retries for load shedding. Legacy server-initiated requests and questions during resource reads are unsupported.
- A terminated stdio process can produce an `*exec.ExitError` when its stdin closes. Log it without converting an otherwise clean shutdown into a failed exit.
- Reload dynamically registered client credentials alongside the token so a daemon restart can refresh an expired token.

## Tests

`internal/<package>/*_test.go` contains unit tests alongside the corresponding
implementation. End-to-end tests in `test/e2e` run the compiled binary as a
subprocess. Use `-short` to skip them.

- `test/e2e/helpers_test.go` builds the binaries once and writes temporary configs.
- `test/e2e/process_test.go` manages subprocesses and readiness checks. `startProxy` waits for `/_readyz`. Use `launchProxy` for failures and slow starts.
- `test/e2e/mcp_test.go` connects MCP clients and checks tool and resource responses.
- `test/e2e/stdio_test.go` — a stdio subprocess proxied over both proxy
  transports: tool/prompt/resource proxying, tool filtering, `env` reaching the
  subprocess, auth, live catalog changes, readiness after a killed subprocess,
  graceful shutdown, and prompt/resource filters refusing what they hide
  (including a read through an exposed template).
- `test/e2e/stdio_stderr_test.go` — a stdio subprocess that floods stderr must
  not deadlock. The SDK drains the pipe and `drainStderr` logs it at debug level.
- `test/e2e/stdio_timeout_test.go` — a stdio tool call that never answers must
  be bounded by `timeout`, not occupy the pipe forever.
- `test/e2e/remote_test.go` checks remote request headers, handshake and RPC
  timeouts and readiness. `test/e2e/reconnect_test.go` covers retry policy and stateful session recovery.
- `test/e2e/protocol_test.go` exercises legacy and modern peers in both
  directions, including elicitation, sampling, roots and busy responses.
- `test/e2e/oauth_test.go` runs the real CLI and daemon with private temporary
  homes. `oauth_helpers_test.go` follows the consent form with a local HTTP client and a restricted
  subprocess PATH, so the operator's desktop browser is never needed.
- `test/e2e/config_test.go` checks HTTPS config redirects, timeout, environment
  expansion, route-specific bearer tokens and the public host guard.
- `test/e2e/catalog_test.go` covers discovery failures, health probes,
  `list_changed` and changes before or between subscriptions.
- `test/e2e/cli_test.go` exercises CLI validation, offline and live diagnostics,
  exit codes and the `panicIfInvalid` startup policy.
- [`testdata/oauth-server/`](testdata/oauth-server/README.md) runs a local
  authorization server and protected MCP endpoints in a separate process.
  Run `go test ./testdata/oauth-server` for its unit tests.
- `testdata/stdio-server/` — the fixture (tools, prompts, resources, a template,
  a failing tool, a tool the filter must block, a `pid` tool, and a 2-per-page
  pagination limit). Run it manually with `go run ./testdata/stdio-server`.

Both fixtures share the root `go.mod`. The Makefile lists their package paths
explicitly because Go skips `testdata` when expanding package wildcards.

The end-to-end tests set shorter timings through config fields (`mcpProxy.startupGracePeriod`,
`options.pingInterval`), which the test configs set to sub-second values.

CI sets `GOFLAGS=-race` so the binaries built by the end-to-end tests
also run under the race detector.

To measure coverage inside the proxy processes, build the test driver first.
It runs from `test/e2e` and passes `GOFLAGS=-cover` to its child builds.
Use a fresh directory for each run to keep earlier executions out of the report.

```sh
coverage=$(mktemp -d)
go test -c -o "$coverage/e2e.test" ./test/e2e
(cd test/e2e && GOCOVERDIR="$coverage" GOFLAGS=-cover "$coverage/e2e.test" -test.timeout=3m)
go tool covdata textfmt -i="$coverage" -pkg=github.com/tbxark/mcp-proxy,github.com/tbxark/mcp-proxy/internal/... -o="$coverage/profile"
go tool cover -func="$coverage/profile"
```

## Docs

`docs/CONFIGURATION.md`, `docs/USAGE.md`, `docs/DEPLOYMENT.md` document the config schema, CLI flags/endpoints, and deployment. Update them when changing flags or config fields. `docs/index.html` and `docs/builder.js` provide the interactive documentation and mcp-proxy JSON configuration builder published via GitHub Pages.
