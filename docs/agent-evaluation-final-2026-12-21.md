# Final blind agent-effectiveness evaluation

Date: 2026-12-21

This report consolidates the independent baseline and four fresh blind
evaluations after the v3.1.0 deployment. Each evaluator used only the native
Google Workspace MCP integration exposed by its harness. They used isolated
Drive prefixes, verified every mutation by MCP read-back, and moved their test
resources to Drive Trash during cleanup. No existing user resources were
intentionally modified.

## Comparative results

| Harness and model | MCP calls | Successful | Deliberate errors | Measured MCP time | Result |
| --- | ---: | ---: | ---: | ---: | --- |
| Antigravity, Helium High | 37 | 32 | 5 | unavailable in harness | Completed discovery, pagination, multi-service reads, staged writes, read-back, and cleanup |
| OpenCode, DeepSeek V4.1 Flash 1214 Free Max | 43 | 40 | 3 | 33,007 ms | Completed all workflows. Direct parallel reads took 1,076 ms, batch took 1,940 ms, sequential reads took 2,141 ms |
| Codex, Terra 6.1 High Fast on MoonWave | 22 | 21 | 1 | partial | Authentication 211 ms, batch 790 ms, individual Drive reads 1,185 ms |
| Claude Code, Haiku 5.5 High | 35 | 31 | 4 | unavailable in harness | Completed the workflow and read-back. One batch item was an intentional mutation rejection |

Counts include intentional invalid-argument, pagination-boundary, upload-path,
and commit-replay probes. No evaluator required human intervention. Approval
was self-service under the autonomous policy, so it verified the safety gate
without measuring a human approval delay.

## What agents could do reliably

- All four harnesses authenticated and discovered the Google Workspace MCP.
- Drive search, metadata reads, content reads, Calendar reads, and Gmail
  metadata reads completed with bounded result limits.
- Staged folder and text-file mutations were committed and verified by read-back.
- Cleanup moved disposable resources to Trash and verified `trashed=true` and
  no active search matches.
- Batch reads preserved item-level outcomes. Direct parallel calls were faster
  than sequential calls in the OpenCode sample, while batch reduced MCP
  round trips and retained partial failure information.
- Invalid arguments and invalid cursors produced recoverable failures. OpenCode
  and Codex surfaced the structured codes directly. Antigravity and Claude Code
  wrapped some single-tool failures as plain text, which is a harness framing
  limitation because the daemon also returns `structuredContent`.

## Confirmed bottlenecks and defects

1. **Drive page-size-one pagination**

   OpenCode received the same Drive file on five successive pages with a new
   cursor each time. The calls succeeded syntactically but made no progress.
   The daemon now routes `google_drive_search` requests with `max_results=1`
   through the local REST path, avoiding the observed hosted cursor behavior.

2. **Staged-list exposure for unbound stateless callers**

   The stateless lifecycle does not provide an MCP session ID, and some gateway
   calls provide no principal metadata. The previous fallback could expose
   ownerless pending writes through `google_write_list_staged`. The daemon now
   returns an empty staged list to an unbound caller. Session IDs and explicit
   principal metadata receive owner-filtered results. The daemon binds its
   single-user bearer credential to a non-reversible per-daemon principal hash.

3. **Mutation retry discoverability**

   The staging manager already retained idempotency records, but mutation
   schemas did not advertise the key. All staged legacy and hosted-write schemas
   now expose optional `idempotency_key`, and stage, list, approve, commit, and
   cancel envelopes return the key and operation state.

4. **Batch mutation error classification**

   A mutation submitted to the read-only batch tool was previously labeled
   `INTERNAL_ERROR`. It is now `APPROVAL_REQUIRED` for a known mutation and
   `INVALID_ARGUMENT` for an unknown tool.

5. **Drive write schema ergonomics**

   `content`, `mime_type`, and local-file `source` now explain their semantics
   directly in `tools/list`. Drive query syntax and the page-size-one behavior
   are also documented in the canonical schema descriptions.

## Context, parallelism, and Code Mode

OpenCode measured direct `Promise.all` fan-out at 1,076 ms, compared with 1,940
ms for the server batch wrapper and 2,141 ms for sequential calls. The batch
wrapper still reduced the protocol call count from three to one and returned
structured per-item failures. This indicates that client-native parallelism is
the fastest path when a harness can safely schedule independent reads. The MCP
batch tool remains useful for clients that cannot run parallel tool calls.

The evaluations did not justify a server-side Code Mode runtime. OpenCode used
client-native execution for timing and parallelism. The other harnesses used
their native MCP call surfaces. The server keeps the standard schemas and
staged mutation policy available to client-native Code Mode without adding a
second sandbox or SDK.

## Interpretation and limitations

- Discovery friction was highest where harnesses lazily loaded schemas. This is
  a harness behavior, not a missing MCP tool surface.
- Antigravity and Claude Code did not expose per-call timers, so their wall-time
  values cannot be compared with OpenCode or Codex.
- OpenCode timing is a single sample per arm and excludes model inference,
  harness discovery, and serialization outside awaited MCP calls.
- The hosted-versus-REST routing difference can change response shape and
  latency. The daemon normalizes cursor envelopes, but provider-specific fields
  remain provenance data.
- Drive Trash cleanup is recoverable cleanup. No permanent-delete tool was
  exposed or used by the benchmark.

## Before and after

Relative to the pre-hardening baseline at `a348425`, the current line adds
runtime schemas, bounded batch reads, durable staged state, configurable
approval policy, restart-time unknown-outcome handling, idempotency retention,
shared structured errors, protocol telemetry, hosted concurrency controls, and
native transport compatibility. The final blind run found the remaining issues
above. This patch addresses the confirmed pagination, staged-list exposure,
idempotency discoverability, batch classification, and Drive schema findings
without adding server-side Code Mode or changing the transport architecture.
