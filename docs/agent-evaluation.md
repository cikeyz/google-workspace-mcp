# Agent workflow evaluation

This record covers the agent-first hardening pass against baseline commit
`a348425c02012d53ed0a567c23e2abafdc97083e`. The evaluation used the built Go
binary with synthetic OAuth files in a disposable state directory. No Google
account or live Workspace resource was touched.

The final authenticated blind comparison across Antigravity, OpenCode, Codex,
and Claude Code is recorded in
[`agent-evaluation-final-2026-12-21.md`](agent-evaluation-final-2026-12-21.md).
The v3.1.1 patch addresses the confirmed pagination, stateless staged-list,
idempotency schema, batch error, and Drive description findings from that run.

## Baseline and current behavior

The baseline had no bounded read batch, runtime JSON Schema enforcement,
configurable approval policy, durable staged-operation recovery, completed-key
idempotency retention, hosted concurrency guard, or hosted circuit breaker.

The current binary was exercised through the actual stdio server and the
Streamable HTTP daemon. Both legacy `2025-11-25` and modern stateless
`2026-07-28` sessions were captured in the opt-in telemetry baseline. The
isolated HTTP run recorded five sessions of each version and 137 tools per
session. Modern requests used the stateless metadata and required protocol
headers. Legacy sessions used the initialize lifecycle. The daemon retains both
paths for client compatibility.

- Stdio advertised 137 tools and staged a `google_docs_create` request. The
  operation appeared in `google_write_list_staged`, then
  `google_write_cancel` removed it.
- A 33-call `google_workspace_batch_read` request was rejected before dispatch
  with a structured `INVALID_ARGUMENT` error because the default limit is 32.
- The Streamable HTTP baseline recorded a median `tools/list` duration of
  3.676 ms for modern sessions and 2.665 ms for legacy sessions. The first
  modern discovery request was a 53.239 ms outlier.
- Telemetry is opt-in through `GOOGLE_WORKSPACE_MCP_TELEMETRY=true` and logs
  only protocol category, lifecycle, status, duration, byte counts, and tool
  count. It excludes credentials, URLs, session identifiers, arguments, tool
  names, and Workspace content.

## Automated checks

The following checks passed on the hardened tree.

```text
go test -count=1 ./...
go vet ./...
gofmt -l .
git diff --check
govulncheck ./...
go build -trimpath ./cmd/google-workspace
```

`go test -race ./...` was attempted, but this Windows environment has no CGO
compiler. CI still runs the race job on Ubuntu.

## Deliberate boundaries

- Durable staging uses atomic private JSON instead of SQLite to keep the
  single-user deployment self-contained and CGO-free. The state includes
  in-flight markers, restart recovery, approval state, and idempotency records.
- The VPS authorization target remains a private single-user service protected
  by the daemon bearer token and network boundary. Multi-user OAuth Protected
  Resource Metadata is deferred until a public multi-principal deployment is
  required.
- No server-side Code Mode or non-standard tool-search RPC was added. Native
  Code Mode and progressive discovery in OpenCode, Claude Code, Codex, and
  Antigravity should be evaluated before introducing another execution layer.
  Client setup and the repeatable offline regression check are documented in
  [`client-native-code-mode.md`](client-native-code-mode.md).
- A global Google quota scheduler and per-principal quota budgets are not
  included. Hosted and daemon concurrency limits, bounded retries, circuit
  breaking, and explicit quota fallback policy provide the lightweight guardrail
  for the current single-user target.
