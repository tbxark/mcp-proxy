# Usage

## CLI

```text
-config string         path to config file or a http(s) url (default "config.json")
-config-origin string  permitted HTTP(S) origin for remote config (repeatable)
-expand-env            expand environment variables in config file (default true)
-http-headers string   optional headers for config URL: 'Key1:Value1;Key2:Value2'
-http-timeout int      timeout (seconds) for remote config fetch (default 10)
-insecure              skip TLS verification for remote config
-authorize string      run a one-time interactive OAuth authorization for the
                        named mcpServers entry, then exit (opens a browser)
-migrate-oauth string  copy legacy OAuth credentials for a named server
-auth-status           list every configured server with its transport and auth
                        state, then exit without contacting downstream servers
-doctor                like -auth-status, but also connects to each remote
                        server to confirm credentials are accepted right now
                        (may refresh an expired OAuth token; never opens a browser)
-check-config          load and validate the config, then exit
-log-level value       log level: debug, info, warn, or error (default info)
-version               print version and exit
-help                  print help and exit
```

## Remote configuration

Treat configuration as executable code. It can launch local processes and
expand environment variables. Prefer HTTPS with certificate verification and
limit write access to the configuration. Even `-auth-status` and `-check-config`
fetch a remote config.

By default the URL in `-config` sets the only trusted origin. To allow a
redirect to another origin, list the initial origin and every permitted
redirect origin. Each entry specifies a scheme, hostname and optional port.
Use the same explicit port spelling as the URL. Paths and wildcards are
rejected. Custom config headers stay on the initial origin.

```bash
mcp-proxy -config https://config.example.org/proxy.json \
  -config-origin https://config.example.org \
  -config-origin https://storage.example.org \
  -check-config
```

## Validating configuration

Use `-check-config` in CI, init containers, or deployment scripts to validate
the proxy settings and every downstream server without binding the HTTP port:

```bash
mcp-proxy -config config.json -check-config
# Config OK: 3 MCP server(s) configured
```

Validation includes transport requirements, absolute HTTP URLs, OAuth callback
safety, authentication tokens, and tool-filter modes. Invalid configuration
exits non-zero with the affected field or server name.

## Endpoints

Given `mcpProxy.baseURL = https://mcp.example.com` and a server key `fetch`:

- For `type: sse`: `https://mcp.example.com/fetch/sse`
- For `type: streamable-http`: `https://mcp.example.com/fetch/mcp`

When a downstream announces that its tools, prompts, or resources changed, the
proxy re-lists them and the new catalog is served live — see the note in
[CONFIGURATION.md](CONFIGURATION.md#mcpservers) for the cases where
notifications cannot arrive. The proxy does not forward progress or logging
notifications.

Tool calls and prompts support [requests for input](CONFIGURATION.md#requests-for-input)
when both sides use MCP 2026-07-28 or later. Legacy server-initiated requests
are unsupported.

## Skills

Clients using MCP 2026-07-28 over Streamable HTTP can discover skills on each
route. When the connected server declares `io.modelcontextprotocol/skills`,
`server/discover` advertises the extension automatically. Discover again after
a downstream reconnect to see updated capabilities.

Use `skills/list` to browse a page of entries, `skills/get` to look up a skill
by its `SKILL.md` URI, and `resources/read` to read its files. Follow
`nextCursor` even when [resourceFilter](CONFIGURATION.md#mcpservers) hides
every entry on a page. The proxy does not advertise `directoryRead` or expose
the Skills methods to SSE or legacy clients.

## Health checks

Two unauthenticated endpoints are always served for liveness/readiness probes
(Docker, reverse proxies, dashboards, monitoring):

- `/_healthz` (liveness) returns `200` as soon as the process serves requests. It
  is about this process only, so it stays `200` even when a downstream is down.
- `/_readyz` (readiness) returns `503` with `"status":"initializing"` until every
  enabled server has finished connecting and mounting its route — or until
  `mcpProxy.startupGracePeriod` elapses, so one slow downstream cannot keep the
  proxy out of rotation — then `200`.
- `/_readyz` returns `503` again with `"status":"degraded"` if a downstream that
  had connected later stops answering: each connection is probed every
  `pingInterval` (default 30s), and
  the servers that failed are listed in `unhealthy`. It takes three failed probes
  in a row, so a busy single-threaded server that misses one probe does not take
  the proxy out of rotation. Servers speaking the modern protocol (2026-07-28,
  which removed ping) are probed with the first page of `tools/list`,
  `prompts/list` or `resources/list` according to their capabilities. Legacy
  connections are still pinged. A confirmed lost session degrades the route
  immediately.
- `/_readyz` returns `503` with `"status":"unavailable"` if there are enabled servers
  but none has mounted yet. Nothing can be named as broken in that case, but every MCP
  route would `404`.
- `GET` returns a JSON status document; `HEAD` returns the same code with an
  empty body. `serverCount` counts enabled servers only.

```bash
curl http://127.0.0.1:9090/_healthz
# {"name":"MCP Proxy","serverCount":3,"status":"ok","version":"1.0.0"}

curl http://127.0.0.1:9090/_readyz
# {"name":"MCP Proxy","serverCount":3,"status":"degraded","unhealthy":["notion"],"version":"1.0.0"}
```

A server that never connected at startup is *not* reported as unhealthy: it has
no route, and keeping the whole proxy out of rotation would take the working
servers down with it. Use `-doctor` or the startup logs to find those.

By default a server that is down at startup stays down until the proxy is
restarted, and a connection that drops stays `degraded`. Set `autoReconnect: true`
on a server (or in `mcpProxy.options` for all of them) to have it repair itself:
the proxy retries an unreachable backend every `reconnectInterval` (default `15s`)
and mounts its route once it connects, and it rebuilds a connection that drops.
This trades the external-restart contract for in-process recovery, which suits a
host where the proxy outlives the app it fronts (e.g. started at login).

The two cases use different timings. A backend that was never up is retried on
`reconnectInterval`. A connection that drops after being healthy is noticed by the
keepalive probe instead, so its recovery is governed by `pingInterval` and the
three-consecutive-failure threshold — about 90s with the defaults. Lower
`pingInterval` to detect and rebuild a drop sooner.

These endpoints never require the proxy auth token, which also means the
`unhealthy` list exposes the first segment of each affected server name.
Bind the proxy to an internal address, or keep the health endpoints on an
internal route in your reverse proxy, if those names are sensitive.

## Auth

If `options.authTokens` is set for a server, requests must include the token in
the `Authorization` header. Both forms are accepted, and the scheme name is
case-insensitive:

```
Authorization: Bearer <token>
Authorization: <token>
```

If your client cannot set headers, a server key such as `fetch/<token>`
can carry a secret in the path. A configured `authTokens` list still
requires a header. The proxy shows `fetch/[redacted]` in its own route
logs, diagnostic reports and public readiness results. Clients can still see
the full server name, and reverse proxies may record the URL. Prefer headers
and rotate any secrets previously exposed in logs or readiness results.

## OAuth-authorizing a downstream server

For servers configured with an `oauth` block (see [CONFIGURATION.md](CONFIGURATION.md#oauth)),
run the authorization flow once, by hand, before starting (or restarting)
the daemon:

```bash
mcp-proxy -authorize notion -config path/to/config.json
```

This opens your default browser to the provider's consent screen, waits
for the local redirect callback, exchanges the code for a token, and saves
it to disk. Run it interactively, in a session with a real browser -
never from an unattended service/container, since it requires you to log
in and approve access.

Once authorized, (re)start the daemon. A server's HTTP route is only
mounted on a successful connect at startup, so if the daemon was already
running when you authorized, restart it now - the new token won't be
picked up otherwise. After that, tokens refresh automatically as they
expire with no further restarts needed. Re-run `-authorize` only if the
server reports the token is no longer valid (e.g. access was revoked).

### Migrating OAuth credentials

Earlier versions shared token files by server name. Each config and
destination now gets a separate store. Stop the old daemon first. If you
know which account and downstream the old files belong to, copy them once
for each trusted entry using the daemon's OS user and config path.

```bash
mcp-proxy -config path/to/config.json -migrate-oauth notion
mcp-proxy -config path/to/config.json -doctor
```

Migration keeps the old files, refuses to overwrite a destination, and
copies the dynamic registration when `clientId` is absent. Verify the new
credentials before retiring the old files. If the previous account or
endpoint is uncertain, run `-authorize` instead. No old token is imported
automatically.

### Authorizing on a machine without a browser

By default the provider redirects the browser to `http://localhost:8090/oauth/callback`,
so the browser has to run on the same machine as `-authorize`. On a headless
server, either forward that port over SSH (`ssh -L 8090:localhost:8090 <server>`)
and open the printed URL locally, or let a reverse proxy on the server receive
the callback:

```jsonc
"oauth": {
  "redirectUri": "https://gateway.example.net/oauth/callback",
  "callbackListen": "127.0.0.1:8090"
}
```

`redirectUri` is what the provider sends the browser to. The reverse proxy
(nginx, Caddy, ...) serves it and forwards `/oauth/callback`, with the path
unchanged, to `callbackListen`, where the listener only exists while
`-authorize` runs. Run `-authorize` on the server, open the URL it prints in a
browser on any device that can reach `redirectUri`, and approve. With a static
`clientId`, register the same `redirectUri` with the provider.
