# Go workspace MCP architecture

This repository is migrating the Google Workspace MCP from the Python v2.6 server to a native Go implementation while keeping the Python server available for rollback.

## Runtime shape

The Go implementation has one shared per-user daemon. T3 and OpenCode connect through thin stdio shims. Windows uses an owner-only named pipe and a single-instance mutex. The daemon owns OAuth state, Google API clients, hosted MCP routing, local REST gaps, staged writes, and audit records.

The public surface preserves all existing `google_*` tool names and four prompts. Overlapping hosted capabilities route through one canonical tool. Hosted-only capabilities use stable `google_<product>_<action>` names. Backend selection and fallback reasons are returned as provenance metadata.

## Backend policy

Hosted Google Workspace MCP is preferred for supported standard capabilities. Local REST is used for capabilities the hosted service does not expose. Automatic read fallback is limited to unsupported capabilities and genuine transport or upstream availability failures after bounded retry. Quota-triggered REST fallback requires explicit operator opt-in and remains read-only. Writes never auto-fail over after an uncertain response.

The account boundary is user-level Workspace access. Admin, Vault, organization Directory, and other organization-only capabilities are excluded.

## Safety contract

Mutating operations retain the existing stage, review, commit, and cancel flow. Stage performs no remote mutation. Commit revalidates current state before sending a request. Drive uploads keep private snapshots, checksum verification, timestamp checks, and ambiguous-response reconciliation.

## Verification gates

The migration is ready for canary only after these checks pass.

- Exact registration parity for the existing tools and prompts
- Deterministic manifest parity against the Python source
- OAuth token compatibility and refresh behavior
- Staging, cancellation, revalidation, and redacted audit tests
- Hosted MCP protocol negotiation and capability discovery
- Quota and transport fallback classification tests
- Drive upload and publication safety regressions
- Windows named-pipe locking and concurrent-session tests
- Go stdio discovery, read, and rollback checks
- Release build, static analysis, vulnerability scan, and footprint measurements

No production or canonical T3 registration is changed by the build itself. Cutover remains a separate reviewed operation.
