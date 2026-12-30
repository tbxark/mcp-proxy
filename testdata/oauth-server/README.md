# Local OAuth and MCP test server

This command runs an authorization server and a protected MCP server on
`127.0.0.1`. It shares the proxy's Go module and runs in its own process.
It has one fictitious user, `fixture-user`, and one tool, `whoami`. Use it
only for local testing. All registrations, codes and tokens live in memory
and disappear when the process stops.

## Automated tests

Run these commands from the repository root.

```sh
go test -count=1 ./testdata/oauth-server
go test -count=1 -run OAuth ./test/e2e
```

The first command checks the fixture's rejection of bad grants and tokens.
The second builds both binaries and exercises the proxy's CLI, callback,
credential store and daemon. It submits the consent form over loopback
using a temporary home directory. It needs no browser or external account.
`make test` includes these tests along with the rest of the proxy suite.

## Manual test

In one terminal, start the provider and leave it running.

```sh
go run ./testdata/oauth-server -port 9200
```

In a second terminal, build the proxy. The subshell keeps test credentials
separate from your usual proxy configuration. Select **Allow** when the
consent page opens, or follow the printed authorization URL yourself.

```sh
make build
(
  set -e
  export HOME="$(mktemp -d)"
  export XDG_CONFIG_HOME="$HOME/.config"
  cat >"$HOME/config.json" <<'JSON'
{
  "mcpProxy": {
    "addr": "127.0.0.1:9201",
    "baseURL": "http://127.0.0.1:9201",
    "name": "local-proxy",
    "version": "1",
    "type": "streamable-http"
  },
  "mcpServers": {
    "secured": {
      "transportType": "streamable-http",
      "url": "http://127.0.0.1:9200/mcp",
      "oauth": {
        "redirectUri": "http://127.0.0.1:9202/oauth/callback",
        "scopes": ["tools:read"]
      }
    }
  }
}
JSON
  ./build/mcp-proxy -config "$HOME/config.json" -authorize secured
  ./build/mcp-proxy -config "$HOME/config.json" -auth-status
  ./build/mcp-proxy -config "$HOME/config.json" -doctor
  ./build/mcp-proxy -config "$HOME/config.json"
)
```

Expect `ok (connected)` in the doctor's report. Connect a Streamable HTTP
MCP client to `http://127.0.0.1:9201/secured/mcp` and call `whoami` with no
arguments. It should return `fixture-user`. Stop the processes with Ctrl+C.
Run the whole subshell again after restarting the provider so that the
proxy registers a new client.

## Other cases

- Omit `-port` for a free ephemeral port. The first stdout line gives the base URL.
- Use `-initial-ttl 5` to exercise refresh after five seconds. The fixture
  rotates the refresh token on every exchange.
- For SSE, set `transportType` to `sse` and use the provider's `/sse` URL.
- Dynamic registration uses HTTP Basic client authentication. To use form
  authentication instead, start the server with
  `-static-redirect http://127.0.0.1:9202/oauth/callback` and add
  `"clientId": "fixture-static"` and `"clientSecret": "fixture-secret"`
  inside `oauth`. Both flows require S256 PKCE.
