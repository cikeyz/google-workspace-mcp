# Agent workflow evaluation

This record covers the agent-first hardening pass against baseline commit
`a348425c02012d53ed0a567c23e2abafdc97083e`. The evaluation used the built Go
binary with synthetic OAuth files in a disposable state directory. No Google
account or live Workspace resource was touched.

## Baseline and current behavior

The baseline had no bounded read batch, runtime JSON Schema enforcement,
configurable approval policy, durable staged-operation recovery, completed-key
idempotency retention, hosted concurrency guard, or hosted circuit breaker.

The current binary was exercised through the actual stdio server and the
Streamable HTTP daemon.

- Stdio negotiated `2025-11-25` and advertised 137 tools.
- A `google_docs_create` request staged successfully, appeared in
  `google_write_list_staged`, and `google_write_cancel` removed it.
- A 33-call `google_workspace_batch_read` request was rejected before dispatch
  with a structured `INVALID_ARGUMENT` error because the default limit is 32.
- The Streamable HTTP daemon accepted authenticated `2025-11-25` initialize and
  `tools/list` requests and advertised 137 tools.
- The local Go SDK currently rejects a `2026-07-28` initialize request because
  that protocol removes the `initialize` method in the SDK version pinned by
  this repository. The hosted adapter already sends the stateless
  `2026-07-28` contract and standard headers. Local HTTP remains on the SDK's
  supported `2025-11-25` contract until the SDK adds the newer local protocol.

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
- A global Google quota scheduler and per-principal quota budgets are not
  included. Hosted and daemon concurrency limits, bounded retries, circuit
  breaking, and explicit quota fallback policy provide the lightweight guardrail
  for the current single-user target.
