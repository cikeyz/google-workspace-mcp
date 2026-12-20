# Hosted MCP and local fallback policy

The adapter uses Google's stateless hosted MCP contract by default with protocol version `2026-07-28`. Callers can set another version with `WithProtocolVersion` for compatibility testing or a future contract revision. Requests are bounded by the hosted concurrency pool and a lightweight per-endpoint circuit breaker.

## Hosted requests

`hosted.Client` sends JSON-RPC 2.0 POST requests with `Content-Type: application/json`, an `Accept` value that permits JSON or server-sent events, and the `MCP-Protocol-Version` header. A configured session is sent as `MCP-Session-Id`.

The initialize request includes `protocolVersion`, `clientInfo`, and `capabilities`. Every request carries the same values under the reserved `_meta` request metadata object. `RequestMetadata` also carries request and trace identifiers when the caller has them. Responses identify the hosted backend, upstream method, and stateless endpoint mode in `provenance`.

The adapter converts non-success HTTP responses, transport failures, and JSON-RPC errors into typed errors. It does not retry or fail over by itself. Routing belongs to the fallback policy so a caller can account for the operation's read/write safety and retry count.

The Go service dispatcher uses the adapter as the primary backend for configured read-only legacy overlaps. It selects `/mcp/v1self` when the equivalent advertises that endpoint and falls back to `/mcp/v1` for tools that require the full endpoint. Exact hosted write overlaps translate their legacy arguments and call the hosted backend only during staged commit. Shape-incompatible or local-only writes use the local REST apply handler. A hosted write error never auto-fails over after the request has been sent.

## Fallback decisions

`fallback.Decide` is read-only by default and fail-closed for writes.

- Unsupported capabilities may use the local REST backend.
- Transport and upstream availability failures use the local REST backend only after the configured retry bound. HTTP 502, 503, and 504 are availability failures.
- Quota, rate, and policy failures never fall back unless `AllowQuotaRESTFallback` is explicitly enabled. That option still applies only to reads.
- Authentication, argument, elicitation, and protocol failures never fall back.
- Hosted writes never auto-fail over, including when quota opt-in is enabled.

Fallback responses should preserve `backend`, `upstream_tool`, `endpoint_mode`, and `fallback_reason` using `fallback.Provenance` or the equivalent response envelope fields. Quota errors keep their retry metadata so an operator can decide whether a break-glass read is appropriate.

All tests use in-memory HTTP servers or typed errors. No credentials or live network calls are required.
