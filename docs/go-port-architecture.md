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
currently negotiates its supported 2025-11-25 protocol and preserves the session
header when the server uses a stateful transport.

The public surface preserves all existing `google_*` tool names and four prompts. Overlapping hosted capabilities route through one canonical tool. Hosted-only capabilities use stable `google_<product>_<action>` names. Backend selection and fallback reasons are returned as provenance metadata.

## Backend policy

Hosted Google Workspace MCP is preferred for supported standard capabilities. Local REST is used for capabilities the hosted service does not expose or whose legacy argument shape cannot be translated safely. Exact hosted write overlaps translate arguments and call the hosted backend only during staged commit. Automatic read fallback is limited to unsupported capabilities and genuine transport or upstream availability failures after bounded retry. Quota-triggered REST fallback requires explicit operator opt-in and remains read-only. Writes never auto-fail over after an uncertain response. Set `GOOGLE_WORKSPACE_MCP_HOSTED_SCHEMA_DISCOVERY=true` in a deployment that wants to refresh hosted `tools/list` schemas before registration. Discovery failures preserve the checked-in manifest schemas.

The account boundary is user-level Workspace access. Admin, Vault, organization Directory, and other organization-only capabilities are excluded.

## Safety contract

Mutating operations retain the existing stage, review, commit, and cancel flow. Stage performs no remote mutation. Commit revalidates current state before sending a request. Drive uploads use resumable sessions, bounded retries, pre-generated IDs where applicable, checksum verification, timestamp checks, and preserved failed operations for inspection or cancellation.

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
