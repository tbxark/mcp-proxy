// Package e2e exercises the compiled proxy over real HTTP connections and
// stdio subprocesses. Tests build the proxy and fixtures once per run, and
// isolate each process in a temporary home. Use -short to skip this package.
//
// The tests are grouped by transport, CLI commands, configuration, OAuth,
// protocol negotiation, catalog discovery and reconnection. Shared helpers
// manage process lifetimes, MCP requests and scripted OAuth redirects.
package e2e
