# MCP Proxy Server

An MCP proxy that aggregates multiple MCP servers behind a single HTTP entrypoint.

## Features

- Proxy multiple MCP clients: aggregate tools, prompts, and resources from many servers.
- Discover and retrieve [MCP skills](docs/USAGE.md#skills) over Streamable HTTP.
- SSE and streamable HTTP: serve via Server‑Sent Events or streamable HTTP.
- Flexible config: supports `stdio`, `sse`, and `streamable-http` client types.
- OAuth client support: authorize once against downstream servers that require interactive OAuth (e.g. Notion), then let the proxy hold and refresh the token for every caller.

## Documentation

- Configuration: [docs/CONFIGURATION.md](docs/CONFIGURATION.md)
- Usage: [docs/USAGE.md](docs/USAGE.md)
- Deployment: [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md)
- [Interactive documentation and config builder](https://tbxark.github.io/mcp-proxy/)

## Quick Start

### Build from source

```bash
git clone https://github.com/tbxark/mcp-proxy.git
cd mcp-proxy
make build
./build/mcp-proxy --config path/to/config.json
```

### Install via Go

```bash
go install github.com/tbxark/mcp-proxy@latest
```

### Docker

The image includes support for launching MCP servers via `npx` and `uvx`.

```bash
docker run -d -p 9090:9090 -v /path/to/config.json:/config/config.json:ro ghcr.io/tbxark/mcp-proxy:latest
# or provide a remote config
docker run -d -p 9090:9090 ghcr.io/tbxark/mcp-proxy:latest --config https://example.com/config.json
```

More deployment options (including docker‑compose) are in [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md).

## Upgrading

The JSON configuration format is unchanged. The container now uses UID/GID
10001. Check [mount permissions](docs/DEPLOYMENT.md#container-permissions)
and [migrate existing OAuth credentials](docs/USAGE.md#migrating-oauth-credentials)
before restarting. Remote config redirects across origins require an explicit
[`-config-origin` list](docs/USAGE.md#remote-configuration).

## Configuration

See full configuration reference and examples in [docs/CONFIGURATION.md](docs/CONFIGURATION.md).
Use the [config builder](https://tbxark.github.io/mcp-proxy/) to set proxy defaults, add MCP servers, and download `config.json`. You can also open [docs/index.html](docs/index.html) locally.

## Usage

Command‑line flags, endpoints, and auth examples are documented in [docs/USAGE.md](docs/USAGE.md).

## Tests

Run `make test` for the full suite, including the tests under `testdata`
that Go skips when expanding `./...`. Use `go test -short ./... ./testdata/oauth-server`
to run the unit tests without starting proxy processes.

Run `go test -count=1 -run OAuth ./test/e2e` to test OAuth through the compiled
proxy. The [local OAuth server](testdata/oauth-server/README.md) runs on loopback
with temporary credentials. No third-party account is required.

## Contributing

Examples for individual third-party or commercial MCP services are not accepted; generic examples live in [docs/CONFIGURATION.md](docs/CONFIGURATION.md).

## Thanks

- This project was inspired by the [adamwattis/mcp-proxy-server](https://github.com/adamwattis/mcp-proxy-server) project
- If you have any questions about deployment, you can refer to  [《在 Docker 沙箱中运行 MCP Server》](https://miantiao.me/posts/guide-to-running-mcp-server-in-a-sandbox/)([@ccbikai](https://github.com/ccbikai))

## License

This project is licensed under the MIT License. See the [LICENSE](LICENSE) file for details.
