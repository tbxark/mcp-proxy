FROM golang:1.26.11-trixie AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY internal/ ./internal/
ARG BUILD_VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-X main.BuildVersion=$BUILD_VERSION" -o /app/mcp-proxy .

FROM node:lts-trixie-slim AS node

FROM ghcr.io/astral-sh/uv:python3.13-trixie-slim

COPY --from=node /usr/local/bin/node /usr/local/bin/node
COPY --from=node /usr/local/lib/node_modules /usr/local/lib/node_modules
RUN ln -s /usr/local/lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm && \
    ln -s /usr/local/lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx && \
    ln -s /usr/local/bin/node /usr/local/bin/nodejs

RUN apt-get update \
 && apt-get install -y --no-install-recommends git ca-certificates libatomic1 \
 && rm -rf /var/lib/apt/lists/*

RUN groupadd --gid 10001 mcp \
 && useradd --uid 10001 --gid 10001 --create-home --home-dir /home/mcp mcp
COPY --from=builder /app/mcp-proxy /main
ENV HOME=/home/mcp
USER 10001:10001
WORKDIR /home/mcp
ENTRYPOINT ["/main"]
CMD ["--config", "/config/config.json"]
