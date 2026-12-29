# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Project

An MCP proxy server (Go, single `main` package, flat layout) that aggregates multiple downstream MCP servers behind one HTTP entrypoint. Each configured downstream server is exposed at its own route (`<baseURL path>/<serverName>/`) via SSE or streamable HTTP.

## Commands

```bash
make build                      # CGO_ENABLED=0 build into ./build/ with version ldflags
go test ./...                   # run all tests
go test -short ./...            # unit tests only (skips the process-spawning end-to-end tests)
go test -run TestName .         # run a single test (all code is in the root package)
make format                     # full pipeline: go fix/fmt/vet, tests, go mod tidy, golangci-lint fmt+run, nilaway
./build/mcp-proxy --config config.json          # run the server
./build/mcp-proxy -check-config --config ...    # validate config and exit
```

`make format` expects `golangci-lint` and `nilaway` to be installed. Run it (or at least `go vet` + tests) before considering a change done.

## Architecture

Request flow: MCP client → HTTP mux (`http.go`) → per-server middleware chain (recover, optional logging, optional bearer-token auth) → `server.MCPServer` (mcp-go) → proxied downstream client (`client.go`).

- `main.go` — flag parsing and dispatch to one of three modes: normal server, `-authorize` (interactive OAuth), or `-auth-status`/`-doctor` (credential diagnostics).
- `config.go` — the config schema, validation, and loading via `confstore` (supports local file or HTTP(S) URL, with env-var expansion). Per-server `Options` inherit from `mcpProxy.options` defaults during `load()`, `toolFilter`/`resourceFilter`/`promptFilter` included; `mcpProxy.options.disabled` is rejected since `disabled` is per-server only. `Duration` fields are JSON strings only (`"30s"`); a bare number is rejected rather than read as nanoseconds.
- `client.go` — wraps mcp-go clients for the three transports (`stdio`, `sse`, `streamable-http`). On startup, each client connects, initializes, and copies the downstream server's tools/prompts/resources/resource-templates onto the local `MCPServer` (with pagination and allow/block filtering of tools, resources and prompts). Every client gets a keepalive probe loop (`options.pingInterval`, default 30s) that drives the health state behind `/_readyz` — a real `tools/list` request on modern protocol connections (2026-07-28 removed ping), ping on legacy ones. `Client.connect` builds the transport, swaps it in under `mu`, and closes the previous one; tool/prompt/resource handlers resolve the live transport through `getClient()` at call time, so reconnecting is transparent to in-flight requests. `Start` gets the long-lived context — mcp-go's SSE transport ties its event stream to it and stdio stores it for request handling — so only `Initialize` is bounded by `connectTimeout`.
- `elicitation.go` — questions a downstream asks in the middle of a call. `forwardWithQuestions` wraps `forward` for tools, prompts and resource reads and passes a question only to the caller of that request.
- `oauth.go` / `oauth_store.go` — OAuth client support for downstream servers requiring interactive auth (e.g. Notion). Tokens and dynamically-registered client credentials persist as JSON under the user config dir (`~/.config/mcp-proxy/oauth/` on Linux) via `FileTokenStore`, so a one-off `-authorize` run shares state with the daemon. `oauthAwareError` decorates connection failures with re-auth hints.
- `doctor.go` — backs `-auth-status` (local-only: config + cached token expiry) and `-doctor` (additionally connects to each remote server; may refresh tokens but never opens a browser).

Key behaviors to preserve:

- HTTP clients force `Accept-Encoding: identity` (`mcpHTTPHeaders` in `client.go`) — some MCP servers otherwise send gzip that mcp-go's JSON decoder can't handle.
- `hostGuardMiddleware` in `http.go` is the DNS-rebinding protection (mcp-go's own is disabled in `newMCPServer`): on loopback connections the Host hostname must be loopback or equal the `mcpProxy.baseURL` hostname, so a same-host reverse proxy can forward its public Host. `/_healthz` and `/_readyz` are unguarded.
- `/_healthz` and `/_readyz` are unauthenticated. `/_healthz` is process liveness; `/_readyz` is 503 until every client mounts, and 503 again (`status: degraded`) once a client that had connected fails `pingFailureThreshold` keepalive probes in a row — one missed probe is not enough, a busy single-threaded downstream simply doesn't answer while it works. Clients that never connected are excluded, so one broken server does not keep the proxy out of rotation; but if *nothing* mounted, readiness is 503 `status: unavailable`, since every route would 404.
- A failed downstream connection is logged but non-fatal unless that server sets `panicIfInvalid`. This covers client *creation* too: a stdio client spawns its subprocess in `newMCPClient`, so a missing command must not abort startup for everyone (`startupFailed` in `http.go` is the single policy point).
- `autoReconnect` (per-server, default off) is opt-in self-healing, with two distinct timings: the startup goroutine in `http.go` retries an unreachable backend every `reconnectInterval` (default 15s) until it connects — mounting the route only then — while a connection that drops after being healthy is rebuilt by the ping task once it fails `pingFailureThreshold` probes in a row, so *its* recovery is paced by `pingInterval`, not `reconnectInterval`. `panicIfInvalid` still fails fast and is checked first, so retrying never overrides it. The route is published only after a successful connect, so readiness keeps treating a never-connected backend as unmounted.
- A `streamable-http` downstream that restarts drops the proxy's session for good: mcp-go turns the 404 into `ErrSessionTerminated` and clears the session id, and the stateful server then rejects every request with a JSON-RPC error, which is not a transport error. `Client.sessionLost` recognizes both (the second by state, `hadSession` per transport, not by the server's wording). The probe skips `pingFailureThreshold` for it; with `autoReconnect`, the probe or the forwarded request that hits it rebuilds the connection at once (`reconnectIfCurrent`, so concurrent callers rebuild once) and `forward` retries that request exactly once. Only a request refused for its session is retried: the server rejected it before dispatch. Replaced streamable-http transports are closed after `retireGrace` (`retire`), not at once, so requests in flight on them come back with that refusal instead of a `context canceled` that could not be told apart from a request that ran.
- Downstream `notifications/*/list_changed` refreshes the proxied catalog live: `connect` registers `OnNotification` before `Start`, and `onDownstreamNotification` re-lists the matching section in a `refreshMu`-serialized goroutine, but only for the live transport — notifications on a retired one are dropped. Modern (2026-07-28) connections opt in through `subscriptions/listen` (`ListenAsync`) with a filter intersected from the downstream's advertised capabilities; legacy stdio/SSE deliver them natively; a legacy `streamable-http` downstream only pushes notifications that ride on an in-flight request's response stream, and mcp-go-based downstreams older than v1.2.0 never broadcast to modern streamable sessions, so for those the catalog still only refreshes on reconnect. `Client.Start` is what installs the notification and request handlers, so it is called for stdio too, although that transport already runs. Progress/logging notifications are not forwarded.
- A question must never reach another caller than the one whose request caused it; when that is not certain, `callAsking` refuses it. A modern downstream answers with `input_required`, which passes through with the caller's own capabilities declared (`WithRequestClientCapabilities`) and no state in the proxy. An older downstream sends `elicitation/create`, forwarded only with `options.forwardElicitation`: over streamable-http mcp-go hands on the context of the call, over stdio nothing names it, so a single call has to be in progress, and a finished one still counts for `questionGrace` (a margin for a server that asks and answers its call without waiting). That is why a stdio call whose caller left or timed out is left to finish instead of cancelled. A modern caller gets such a question as `input_required` while the call is parked under a random one-time `requestState`; an older one is asked on its own POST stream, for which the route hands out session IDs (`callerSessionIDs`) but still accepts any.
- An open question stops the request timeout (`forwardWithQuestions` applies it, not the transport) and the keepalive probe, and a call that asked is never replayed by `forward`. mcp-go gives a streamable-http client 30 seconds to answer; `answerTransport`, the token refresh in `elicitationHandler` and `earlyRefreshTokenStore` are there to get past that. An answer that cannot be delivered ends the call, because the downstream would wait for it for ever.
- `Client.Close` swallows `*exec.ExitError`: a stdio server that exits non-zero when its stdin closes is not a shutdown failure, and would otherwise make the proxy exit non-zero.
- `shutdown` sets `shuttingDown` before it walks the clients map, and a startup goroutine that finishes after that closes its own client. `newMCPClient` takes no context and has already spawned the subprocess, so `cancel()` alone would leak it.
- OAuth dynamic client registration (empty `clientId`) is reloaded from disk on daemon start; without this, token refresh silently fails.

## Tests

```
<file>_test.go        unit tests, in the root package next to the code they cover
test/e2e/             end-to-end tests (package e2e), skipped under -short
testdata/stdio-server downstream MCP server fixture
```

Go requires a package's white-box tests to sit in its own directory, so the unit
tests stay in the root. The end-to-end tests drive the **compiled binary** as a
subprocess instead of calling into the package, which is why they can live under
`test/e2e/` and run with `t.Parallel`.

- `test/e2e/helpers_test.go` — builds both binaries once, boots the proxy
  (`startProxy` waits for `/_readyz`; `launchProxy` doesn't, for the cases that
  never become ready), and talks MCP to it.
- `test/e2e/stdio_test.go` — a stdio subprocess proxied over both proxy
  transports: tool/prompt/resource proxying, tool filtering, `env` reaching the
  subprocess, auth, readiness after a killed subprocess, graceful shutdown, and
  prompt/resource filters refusing what they hide (including a read through an
  exposed template).
- `test/e2e/stdio_stderr_test.go` — a stdio subprocess that floods stderr must
  not deadlock: the proxy drains it via `drainStderr`.
- `test/e2e/stdio_timeout_test.go` — a stdio tool call that never answers must
  be bounded by `timeout`, not occupy the pipe forever.
- `test/e2e/elicitation_test.go` — what a stdio downstream sends on its own: a
  question reaching its caller for both protocol eras on either side, being
  refused while a second call is in progress, and `list_changed`. The same for
  streamable-http is in the unit tests (`elicitation_test.go`).
- `test/e2e/remote_test.go` — the outbound half, against an in-process
  `httptest` MCP server: the config's `headers` and `Accept-Encoding: identity`
  actually reaching the downstream, a slow server not blocking readiness, a
  vanished one degrading it, an all-unreachable config reporting `unavailable`,
  a modern caller through a legacy downstream, `list_changed` refreshing the
  catalog, and a stateful downstream restart recovering its session.
- `test/e2e/cli_test.go` — `-version`, `-check-config`, `-auth-status`, and the
  `panicIfInvalid` startup policy.
- `testdata/stdio-server/` — the fixture (tools, prompts, resources, a template,
  a failing tool, a tool the filter must block, a `pid` tool, one that asks the
  user, one that registers another tool, and a 2-per-page pagination limit).
  `MCP_PROXY_TEST_LEGACY=1` makes it a server from before 2026-07-28. Under
  `testdata` so `go build ./...` and the linters skip it;
  `go run ./testdata/stdio-server` works for manual poking.

Because the e2e tests run the real binary, they cannot patch package variables:
the timings they depend on are config fields (`mcpProxy.startupGracePeriod`,
`options.pingInterval`), which the test configs set to sub-second values.

One thing that misleads here: mcp-go's client *and* `client.go`'s own loops both
follow list cursors, so a pagination regression only shows up if both break.

## Docs

`docs/CONFIGURATION.md`, `docs/USAGE.md`, `docs/DEPLOYMENT.md` document the config schema, CLI flags/endpoints, and deployment. Update them when changing flags or config fields. `docs/index.html` is the online Claude-config converter published via GitHub Pages.
