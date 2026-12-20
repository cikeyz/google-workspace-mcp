# Google Workspace MCP telemetry baseline

Date: 2026-12-20, Asia/Manila

This baseline was captured before any P0 or P1 behavioral remediation. It uses
the isolated Go daemon built from this checkout and bound to `127.0.0.1:8766`.
The production daemon, T3, and individual harness configurations were not
modified.

## Instrumentation

Telemetry is disabled unless `GOOGLE_WORKSPACE_MCP_TELEMETRY=true` is set. When
enabled, the daemon writes JSON events to stderr. Events contain the transport,
sanitized method category, protocol version and source, lifecycle category,
HTTP verb when present, status, duration in microseconds, byte counts, session
presence, and tool count for `tools/list`.

The instrumentation excludes URLs, authorization values, session identifiers,
tool names, arguments, and Workspace results. A scan of the captured log found
no matches for authorization labels, bearer values, URLs, tool names, argument
fields, or OAuth token fields. All 50 telemetry events parsed as valid JSON.

## Probe

The probe created five fresh Streamable HTTP client sessions for each protocol
version and performed `tools/list`, then closed each session.

- Modern protocol `2026-07-28`
- Legacy protocol `2025-11-25`
- 137 tools returned in every session for both versions
- 50 telemetry events total, 25 per protocol
- No Workspace mutation or user-data read occurred

The probe used the MCP Go SDK as an independent client. This establishes daemon
behavior and server-side protocol use. It does not claim that every T3 harness
uses the same protocol without enabling telemetry on the daemon reached by that
harness.

## Server ingress latency

Durations are measured by the daemon HTTP wrapper from request entry through
response writing. They include local JSON decoding, dispatch, handler work, and
response encoding. They exclude model inference and client orchestration.

| Protocol | Ingress method | HTTP status | Samples | Median | P95 | Maximum |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| 2026-07-28 | `server/discover` | 200 | 5 | 1,114 us | 1,582 us | 53,239 us |
| 2026-07-28 | `tools/list` | 200 | 5 | 3,676 us | 3,799 us | 4,574 us |
| 2025-11-25 | `initialize` | 200 | 5 | 1,058 us | 1,061 us | 1,066 us |
| 2025-11-25 | `notifications/initialized` | 202 | 5 | 525 us | 1,055 us | 1,190 us |
| 2025-11-25 | `tools/list` | 200 | 5 | 2,665 us | 2,698 us | 3,134 us |

The modern discovery maximum includes the first request in the fresh process.
The remaining four discovery requests were between 1,062 us and 1,582 us.

The legacy client also made one `GET` transport probe per session. Stateless
Streamable HTTP correctly returned 405 for those probes. They are transport
compatibility checks, not Workspace or JSON-RPC tool failures.

The HTTP ingress events identify the legacy protocol from its
`MCP-Protocol-Version` header. The nested SDK method middleware cannot see that
HTTP header on later legacy requests, so its corresponding `tools/list` event
records protocol version and lifecycle as `unknown`. The HTTP event is the
authoritative boundary measurement for those requests.

## Resource snapshot

After the probes completed, the isolated daemon had this Windows process
snapshot.

- Working set: 20 MiB
- Private memory: 52.4 MiB
- Accumulated CPU: 0.14 seconds
- Listener: `127.0.0.1:8766`

This is one idle local process snapshot, not a capacity benchmark.

## Interpretation

- The daemon accepted both protocol lifecycles over Streamable HTTP.
- Modern discovery and legacy initialization were observed at the server
  ingress boundary.
- Tool discovery returned the same 137-tool catalog for both versions.
- The largest observed server-side cost in this baseline was the 137-tool JSON
  response, with a median of 3.676 ms for modern requests and 2.665 ms for
  legacy requests.
- No behavioral remediation, routing change, authorization change, or T3
  configuration change was made as part of this baseline.

The raw sanitized log and probe are retained in the task scratch directory.
