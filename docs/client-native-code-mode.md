# Client-native Code Mode compatibility

This server exposes the standard MCP tool surface and does not add a server-side
Code Mode runtime, a generated tool-search RPC, or a custom execution endpoint.
Agents that support Code Mode should use their own native execution and discovery
features against this server's ordinary `tools/list` and `tools/call` methods.

## Compatibility contract

- Canonical legacy names remain the `google_*` names advertised by the embedded
  manifest.
- Reads return cursor envelopes with `items`, `next_page_token`, `has_more`, and
  `result_count` where the tool is paginated. Feed `next_page_token` back
  verbatim as `page_token`.
- Writes retain the staged flow. Call the canonical write tool, inspect its
  preview and `operation_id`, then call `google_write_commit` or
  `google_write_cancel`. A commit that cannot establish the remote outcome is
  reported as an unknown outcome and must be inspected before retrying.
- Drive content writes verify the remote length and SHA-256 readback before a
  successful result. A failed readback remains an unknown write outcome because
  the remote upload may already exist.
- The stdio server and stdio shim support clients that launch a local process.
  The daemon exposes the standard Streamable HTTP endpoint at `/mcp` with the
  configured bearer-token policy.

## Client setup

Configure the MCP server through the client's normal MCP settings. A stdio
client launches `google-workspace` directly. A client using the shared daemon
points its MCP URL at `http://127.0.0.1:8765/mcp` or the configured HTTPS proxy.
No client needs a server-specific Code Mode flag or RPC.

Once connected, a native Code Mode agent can discover tools progressively and
execute ordinary calls. Keep the execution policy in the client. The server
continues to enforce argument validation, staged-write approval, pagination
cursor checks, and redacted audit events for every transport.

## Evaluation boundary

The repository's repeatable offline check is
`scripts/agent-regression-benchmark.ps1`. It exercises the Drive content
readback, calendar defaults, pagination cursor, and mutation safety regressions
without Google credentials or Workspace writes. Use `-Full` for the complete Go
suite. The check measures local test elapsed time for trend visibility. It is not
a live Google latency claim and does not certify a client's own Code Mode
implementation.
