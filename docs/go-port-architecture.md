# Go workspace MCP architecture

The Google Workspace MCP runtime is implemented entirely in Go. The checked-in
manifest is the authoritative compatibility inventory and is embedded into the
binary at build time.

## Runtime shape

The Go implementation supports one shared per-user daemon. Run `google-workspace daemon` to expose the MCP Streamable HTTP endpoint on the loopback address in `GOOGLE_WORKSPACE_MCP_DAEMON_ADDR` (default `127.0.0.1:8765`). T3 and OpenCode can use `google-workspace shim` as a thin newline-JSON stdio bridge, with `GOOGLE_WORKSPACE_MCP_DAEMON_URL` selecting the daemon endpoint. The daemon owns OAuth state, Google API clients, hosted MCP routing, local REST gaps, staged writes, and audit records. The default command remains a standalone stdio server for rollback and clients that do not use a daemon.

For a VPS deployment, bind the daemon to the required interface and set
`GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN`. Daemon mode requires this Bearer token by
default. An unauthenticated loopback daemon requires the explicit
`GOOGLE_WORKSPACE_MCP_ALLOW_INSECURE_LOOPBACK=true` opt-out. The hosted adapter
uses the 2026-07-28 protocol and standard MCP request headers. The local Go SDK
supports modern 2026-07-28 stateless discovery and legacy initialization
versions. The daemon remains stateless, and the stdio shim preserves negotiated
protocol headers for legacy clients.

The daemon supports opt-in redacted telemetry with
`GOOGLE_WORKSPACE_MCP_TELEMETRY=true`. JSON events are written to stderr and
contain only transport, method category, protocol version, lifecycle, HTTP
method, status, duration, byte counts, and tool-list counts. URLs, credentials,
session identifiers, tool names, arguments, and Workspace results are excluded.

The public surface preserves all existing `google_*` tool names and four prompts. Overlapping hosted capabilities route through one canonical tool. Hosted-only capabilities use stable `google_<product>_<action>` names. The runtime also exposes `google_workspace_batch_read` for bounded read-only fan-out and optional compact or service-specific discovery profiles. Backend selection and fallback reasons are returned as provenance metadata.

## Backend policy

Hosted Google Workspace MCP is preferred for supported standard capabilities. Local REST is used for capabilities the hosted service does not expose or whose legacy argument shape cannot be translated safely. Exact hosted write overlaps translate arguments and call the hosted backend only during staged commit. Automatic read fallback is limited to unsupported capabilities and genuine transport or upstream availability failures after bounded retry. Quota-triggered REST fallback requires explicit operator opt-in and remains read-only. Writes never auto-fail over after an uncertain response. Hosted `tools/list` schema discovery runs by default and can be disabled with `GOOGLE_WORKSPACE_MCP_HOSTED_SCHEMA_DISCOVERY=false`. Discovery failures fail closed for hosted-only tools and retain checked-in compatibility schemas for legacy tools. Hosted requests share a bounded concurrency pool and per-endpoint circuit breaker.

The account boundary is user-level Workspace access. Admin, Vault, organization Directory, and other organization-only capabilities are excluded.

The server does not add a second Code Mode or tool-search protocol. OpenCode,
Claude Code, Codex, and Antigravity can use their native progressive discovery
and code execution features against the standard MCP surface. A server-side
sandbox remains a future measured option only if client-native execution does
not provide equivalent context, latency, or interoperability benefits.

## Safety contract

Mutating operations retain the existing stage, review, commit, and cancel flow. Stage performs no remote mutation. Commit revalidates current state before sending a request and persists an in-flight marker before invoking the provider. A restart during that marker is classified as an unknown outcome and is never retried automatically. Approval policy is configurable as `autonomous`, `risk_based`, or `strict`. Drive uploads use resumable sessions, bounded retries, pre-generated IDs where applicable, checksum verification, timestamp checks, and preserved failed or unknown-outcome operations for inspection or cancellation. Direct tools, batch reads, hosted-only tools, and REST fallback all emit the same redacted audit events and structured error envelopes.

Commit refuses to start a mutating operation when its commit-start audit record cannot be persisted.

## Verification gates

The migration is ready for canary only after these checks pass.

- Exact registration parity for the existing tools and prompts
- Deterministic manifest validation from the embedded Go inventory
- OAuth token compatibility and refresh behavior
- Staging, cancellation, revalidation, and redacted audit tests
- Hosted MCP protocol negotiation and capability discovery
- Quota and transport fallback classification tests
- Drive upload and publication safety regressions
- Loopback daemon binding, bearer auth, and concurrent-session tests
- Go stdio discovery, read, and rollback checks
- Release build, static analysis, and package checks
- Vulnerability scan and footprint measurements before production rollout

No production or canonical T3 registration is changed by the build itself. Cutover remains a separate reviewed operation.
