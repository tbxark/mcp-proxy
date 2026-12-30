# Deployment

## Docker

Run with a local config file mounted into the container:

```bash
docker run -d \
  -p 9090:9090 \
  -v /path/to/config.json:/config/config.json:ro \
  ghcr.io/tbxark/mcp-proxy:latest
```

Or reference a remote config URL:

```bash
docker run -d -p 9090:9090 \
  ghcr.io/tbxark/mcp-proxy:latest \
  --config https://example.com/config.json
```

The image supports launching MCP servers via `npx` and `uvx` out of the box.

## Docker Compose

Minimal compose file:

```yaml
services:
  app:
    image: ghcr.io/tbxark/mcp-proxy:latest
    pull_policy: always
    volumes:
      - ./config.json:/config/config.json:ro
    ports:
      - "9090:9090"
    restart: always
```

Serving the config via an internal file server (no host mount into `app`):

```yaml
services:
  caddy:
    image: caddy:latest
    pull_policy: always
    expose:
      - "80"
    volumes:
      - ./config.json:/config/config.json:ro
    command: ["caddy", "file-server", "--root", "/config"]

  app:
    image: ghcr.io/tbxark/mcp-proxy:latest
    pull_policy: always
    ports:
      - "9090:9090"
    restart: always
    depends_on:
      - caddy
    command: ["--config", "http://caddy/config.json"]
```

## Reverse proxy

When mcp-proxy listens on loopback behind nginx/Caddy, forward the public Host that matches the hostname of `mcpProxy.baseURL` (or use `localhost`): on loopback connections any other Host value is rejected with `403 Forbidden` as DNS-rebinding protection.

## Container permissions

The image runs the proxy and stdio servers as UID/GID `10001:10001` with
`HOME=/home/mcp`. Grant that user read access to the mounted config and
execution rights on any mounted commands. Keep secrets private. On Linux
you can grant just this UID access with `setfacl -m u:10001:r config.json`.

Mount a writable home to retain OAuth credentials and the `npx` and `uvx`
caches across container replacements. For a new directory on Linux, run
`sudo install -d -m 0700 -o 10001 -g 10001 ./mcp-home`.

```bash
docker run -d \
  -v "$PWD/mcp-home:/home/mcp" \
  -v /path/to/config.json:/config/config.json:ro \
  -p 9090:9090 \
  ghcr.io/tbxark/mcp-proxy:latest
```

Before removing an old root container, back up its
`/root/.config/mcp-proxy/oauth/` if it has credentials. Copy that directory
into `./mcp-home/.config/mcp-proxy/oauth/` and make the copy accessible only
to UID 10001. Run [the migration](USAGE.md#migrating-oauth-credentials)
with the same mounts and config path as the new container. For example,

```bash
docker run --rm \
  -v "$PWD/mcp-home:/home/mcp" \
  -v /path/to/config.json:/config/config.json:ro \
  ghcr.io/tbxark/mcp-proxy:latest \
  -config /config/config.json -migrate-oauth notion
```

Check existing commands for absolute paths under `/root` and for relative
paths that depend on the working directory. The new working directory is
`/home/mcp`. Use separate private home mounts for unrelated deployments.

## Security Notes

- Prefer `authTokens` per downstream server; only use the `mcpProxy` default when appropriate.
- Prefer header authentication. A [token in the route](USAGE.md#auth) can reach clients and reverse proxy logs even when proxy diagnostics hide it.
- Set `options.panicIfInvalid: true` for critical servers to fail fast on misconfiguration.

