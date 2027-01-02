# Google Workspace MCP changelog

## Unreleased

- Added full MCP server identity metadata (`Title`, `Description`, `WebsiteURL`,
  and compact `<= 4 KiB` inline `Icons` data URI), an unauthenticated
  loopback-guarded `GET /favicon.ico` endpoint with optional
  `GOOGLE_WORKSPACE_MCP_ICON_PATH` override (`<= 24 KiB` PNG/SVG/ICO/WebP),
  read-only `google-workspace://server/info` and `google-workspace://auth/status`
  resources, `resource_link` cards on `google_drive_get`, prompt
  `completion/complete` autocomplete with argument titles and icons, actionable
  recovery hints on tool errors, vendor-namespaced `_meta` keys
  (`com.cikeyz.googleworkspace/*`) with bare fallbacks, accurate tool
  `DestructiveHint`/`OpenWorldHint` annotations, monotonic batch read progress
  reporting on direct stdio sessions, and non-deprecated
  `CrossOriginProtection` + loopback `Host` wrapping on the daemon MCP route.

## v3.2.0 (2027-01-02) - Remote file transfer, native Go tunnel, and hardening

- Added authenticated binary file transfer endpoints (`/files/download`,
  `/files/upload`, `/files/upload-and-stage`, `/files/tickets/`, and
  `/files/auth-check`) on the daemon plus an opt-in 1-RTT local `fileBridge` in
  `cmd/ssh-tunnel`, allowing remote MCP clients to download directly to local
  disk (with HTTP `Range` resume and zero server download spooling) and upload
  from configured laptop roots into immutable stage-time server blobs.
- Hardened staged upload integrity, OAuth recovery, schema validation, and
  tunnel liveness: persisted stage-time SHA-256/size/modtime baselines across
  daemon restarts, prevented `ForceRefresh` from binding future OAuth refreshes
  to a short-lived request context, fixed enum type-confusion in `jsonEqual`,
  avoided false SSH keepalive kills during active bulk transfers, cached
  `registry.Load`, and reused 8 MiB resumable upload chunk buffers.
- Fixed tool discovery for strict MCP clients. All tools now advertise object
  output schemas. Read staged writes from `google_write_list_staged` under
  `result`. Hosted arrays, scalars, and null use the same field. Existing
  object responses keep their original fields.
- Added a native Go tunnel binary (`cmd/ssh-tunnel`, backed by `internal/tunnel`)
  that runs the local HTTP/1.1 keep-alive proxy, pooled in-process SSH lanes,
  TLS-raced Cloudflare WebSocket dialer, and raw TCP relay in a single
  zero-console Windows process (replacing the multi-process Bun/OpenSSH wrapper,
  which remains under `scripts/tunnel/`).
- Added an optional Windows tunnel script and guide for reaching a daemon on a
  private server through Cloudflare Access, with a local HTTP/1.1 keep-alive
  proxy, optional multi-tunnel pooling, TLS edge racing, auth-failure halt
  protection, and high-priority CPU scheduling.

## v3.1.1 (2026-12-21) - Blind benchmark remediation

- Routed Drive page-size-one searches through local REST to avoid the observed
  hosted cursor repetition defect.
- Hid staged operations from unbound stateless callers while preserving
  session, principal, and explicit metadata owner filtering.
- Advertised mutation `idempotency_key` fields and returned idempotency keys and
  operation states in stage, list, commit, and cancel envelopes.
- Classified read-batch mutation probes as `APPROVAL_REQUIRED` and unknown
  tools as `INVALID_ARGUMENT`.
- Clarified Drive query, inline-content, MIME type, and local upload-path
  schemas.
- Added the final blind agent-effectiveness report and regression coverage for
  these contracts.

## v3.1.0 (2026-12-21) - Agent-first safety and performance hardening

- Added agent-first execution controls without removing compatibility tools.
  Manifest and hosted calls now enforce runtime schemas, return stable
  structured errors, and emit redacted audit events across direct, batch,
  hosted, and REST fallback paths.
- Added `google_workspace_batch_read` with configurable 32-call and 8-way
  parallel defaults, compact and service-specific exposure profiles, and
  `google_write_approve` for configurable autonomous, risk-based, or strict
  mutation policy.
- Made staged state restart-safe with atomic private JSON persistence,
  rehydration, in-flight unknown-outcome markers, owner checks, and durable
  idempotency-key retention.
- Bounded hosted MCP concurrency and added per-endpoint circuit breaking while
  preserving explicit quota fallback policy and no automatic write failover.
- Documented the client-native Code Mode decision and recorded reproducible
  stdio and Streamable HTTP agent workflow checks in
  `docs/agent-evaluation.md`.

- Restored Sheets safety defaults and acknowledgement gates, hardened malformed
  input handling, restored Google-native Drive exports, and normalized hosted
  pagination envelopes.
- Preserved the legacy `inherit_from_before=true` Sheets default, restored the
  50-request Docs and Slides batch cap, bounded stdio shim concurrency, and
  suppressed responses for canceled requests.
- Added regression coverage for hosted result shapes, Drive slicing, Sheets
  formula protection, Gmail label mutations, and handler panic isolation.
- Hardened hosted read routing with legacy-to-hosted argument translation and
  legacy list-result normalization. Protocol failures now fail closed as
  documented, while transport retries use bounded backoff and `Retry-After`.
- Revalidated Drive replacement targets and permission state, detected content
  changes in value-based snapshots, requested Drive replacement checksums, and
  preserved MIME types for common upload extensions.
- Restored Gmail search metadata parity, parallelized universal search fan-out,
  added HTTP deadlines and cancellation propagation, and recorded commit-start
  audit events with target IDs and argument digests.
- Made credential replacement preserve the previous token on publication
  failure and made release publication update existing releases idempotently.
- Removed total HTTP deadlines from streaming paths, bounded JSON calls and
  Retry-After waits, kept the stdio shim alive across per-request failures, and
  preserved usable in-memory OAuth tokens when persistence temporarily fails.
- Commit now refuses to start a mutation when its commit-start audit record
  cannot be persisted. Existing release reruns verify the tag commit and remove
  stale release assets before upload.
- Pinned the supported toolchain to Go 1.27.5, which includes fixes for the
  standard-library vulnerabilities reported against Go 1.27.0.
- Added race-detector and `govulncheck` checks to the release validation record.
- Kept hosted MCP canary status conservative. No authenticated live hosted canary
  is asserted by repository validation, and the checked-in manifest remains
  `documented_only` until a reproducible canary record exists.
- Expanded and documented the full user-level OAuth scope set, including Gmail
  settings, Chat spaces and memberships, Chat space settings, and
  `userinfo.email`.

## v3.0.1 (2026-12-20) - Go security baseline and hosted routing

Prepared patch history for the Go 1.27.5 security baseline and hosted routing hardening. The work was superseded by v3.1.0 before a standalone v3.0.1 tag was created. See [the retained release note](docs/releases/v3.0.1.md).

## v3.0.0 (2026-12-19) - native Go runtime

See the [curated release notes](docs/releases/v3.0.0.md) for the migration,
transport, fallback, validation, and artifact details.

- Removed the retired legacy runtime, setup helpers, manifest generator, and
  legacy-only documentation and tests after preserving an external workspace
  backup.
- Made the Go manifest authoritative and documented the supported stdio,
  Streamable HTTP daemon, and stdio shim transports.
- Added a pull request template with traceability, safety, and Go validation
  requirements.

## v2.6.0 (2026-11-22) - Drive v3 hardening and timestamp metadata

**BREAKING (Drive-only):** `google_drive_share` no longer permits public link
sharing merely because `email` is empty. To intentionally create an
anyone-with-link permission, supply `anyone_with_link_acknowledged=True`.
Downloaded file basenames are now ID-prefixed to prevent collisions. Existing
callers that rely on the previous share default or local download filenames
must migrate. No tools removed, no new OAuth scopes: now 90 tools + 4 prompts (17 Drive additions).

- Drive completion: 3 more tools for staged in-place binary content replacement
  (new revision, original Drive ID and sharing preserved), read-only pinned
  binary revision downloads with checksum checks, and staged typed Drive label
  modifications. Replacements require explicit acknowledgement and revalidate
  both source bytes and the current Drive file. Historical binary revisions
  must be marked Keep Forever, either through the UI or the additional staged
  `google_drive_revision_pin` tool (explicit retention approval; storage and
  200-pinned-revision limit). Google-native editor revision exports are not
  covered by this download tool.
- Drive breadth: 13 additional tools for account/storage capabilities, shared drive
  discovery, change polling, revision/comment/label reads, staged restoration,
  shortcut creation, explicit permission revocation, metadata editing and
  staged comments/replies. No new OAuth scope is required for these methods.
- Timestamps: staged `google_drive_upload`, `google_drive_create_file` and
  `google_drive_copy` accept optional RFC 3339 `created_time` and
  `modified_time` with explicit offsets; `google_drive_update` accepts
  `modified_time`. Commit responses include the actual timestamps and a
  comparison to requested instants. Drive metadata does **not** alter
  upload/activity/audit history.
- Integrity: pre-generate a Drive file ID before staged binary uploads for
  retry/ambiguity recovery, and check SHA-256 checksums when supplied by Drive.
  Existing local downloads are never overwritten; checksum mismatches refuse
  to publish a local file.
- Upload: stream SHA-256 instead of loading the entire local file into RAM;
  revalidate file hash, size, mtime, folder type and destination capability
  at commit. Preserve resumable media and bounded chunk retries.
- Sharing: require explicit acknowledgement for public links; validate target
  and permissions at stage and commit; permissions audit lists all pages.
- Organize: revalidate versions, names, modified times and parents for copy,
  move, rename and trash; validate destination folders, infer the source
  parent on single-parent moves, and refuse to copy folders.
- Downloads: sanitize local basenames, enforce filesystem-safe length,
  prepend file ID, download to unique temporary files, and atomically finalize
  only successful transfers.
- Shared drives: use `supportsAllDrives`; search/recent can target
  `drive_id`. Return `incomplete_search` for incomplete Drive list results.
- Correctness: RFC 3339 offset-minute validation; streamed UTF-8 Drive text
  pagination without byte/character mismatches; download collisions never
  overwrite existing user files.
- Hardening: more bounded `_exec` calls, narrower default metadata
  projections, nanosecond-accurate timestamp comparisons, fail-closed
  capability checks, and safely paginated permission snapshots.
- Verification: offline Drive unit tests added to CI, Python 3.11 and 3.14
  hygiene checks passed. No authenticated live upload, shared-drive workflow,
  or Cloud Console inspection performed for this release PR.
- Migration / Cloud Console audit: `docs/DRIVE-HARDENING.md`.
- Rollback: pin the `v2.5` tag and restart the MCP host. Existing staged
  operations are per-process and will be discarded on restart.

## v2.5.0 (2026-09-07) - Efficiency: parallel fan-outs, keep-alive, tighter reads

Non-breaking: no new tools, no signature changes, no new scopes. Same 73 tools
+ 4 prompts, measurably less waiting.

- Parallel fan-outs: universal search queries sources concurrently, Gmail
  metadata batches fetch in parallel chunks (order preserved), chat space
  fan-out runs bounded-parallel. Single-source calls are byte-identical to
  before (no thread pool when there is nothing to parallelize).
- Keep-alive: one TLS session per thread instead of a fresh handshake per API
  call. `_STAGED` is now lock-guarded for the threaded paths; service and
  credential caches were audited benign under threads.
- Tighter reads: Drive content stops downloading once the requested window is
  filled (body_chars is exact only when text_truncated is false); calendar
  revalidates fetch etag+updated only; Gmail label ops fetch labelIds only.
- `docs_append` no longer refetches the whole doc at commit: reuses the staged
  offset under the existing revision pin. Batch commits honor the server's
  Retry-After instead of blind exponential backoff.
- Bug fix: Slides table cell text now extracts (cells live under text/
  TextContent, not content). Previously table text silently came back empty.
- Not shipped: a bounded Slides pageElements mask. Probed live and reverted:
  the API rejects selection of group.children and placeholder, so any mask
  either 400s or silently drops group text. Full fetch stays until the API
  allows proper sub-selection.
- Verified: 12/12 parity checks live (window correctness, full-read exactness,
  paging, universal shape, append content, zero residue), full battery green
  except the pre-existing docs_read fixture gap.
- Rollback: pin the v2.4 tag and restart the host.

## v2.4.0 (2026-09-07) - Docs/Slides staged writers

Non-breaking: 2 new tools (71 to 73), no signature removals. No new scopes,
no re-auth.

- `google_docs_update`: staged batchUpdate (insertText, deleteContentRange,
  replaceAllText, updateTextStyle). Allowlist-enforced, 50 requests / 50k chars
  caps, per-request human summaries, tab-aware index bounds from a fresh fetch,
  revisionId revalidate + writeControl pin. Empty-find replace refused.
- `google_slides_update`: staged batchUpdate (createSlide, insertText,
  deleteText, deleteObject, replaceAllText). Target IDs verified against a
  fresh fetch at stage; deletes need destructive_acknowledged, deck-wide
  replace needs deck_wide_acknowledged (else scope pageObjectIds).
- Honesty note: batches apply sequentially, not atomically. A late failure can
  leave early requests applied. Both tools say so in checks; keep batches small
  and single-intent.
- Infra: `_WRITE_TIMEOUT=60`, batch commits are the first real `_exec`
  kind=commit consumers; audit scrubber logs request histograms, never text.
- E2E backfill: v2.3 tools get live cycles (STAR restore, create/read/trash,
  dimension N to N+1, RSVP refusal paths, read-state pair, writers end to end).
  Chat read-state commits are environment-gated (need a Chat app configured;
  battery skips with reason otherwise). `docs_read live` still needs the
  GW_FIXTURE_DOC_ID fixture (pre-existing).
- Doc sweep: SKILL matrix/inventory at 73 tools + 4 prompts, 19 scopes;
  server-inventory tool list rewritten.
- Deferred again: MCP Tasks extension (Python SDK still ships no runtime),
  Resources primitive, directory search.
- Rollback: pin the v2.3 tag and restart the host.

## v2.3.0 (2026-09-06) - First-party parity + MCP SDK 2.x

Non-breaking: 17 new tools (54 to 71) + 4 prompts, no signature removals.
Existing callers keep working; `google_chat_send` gains an optional
`thread_name`, calendar reads/writes gain an optional `calendar_id`,
`google_calendar_patch` gains optional `attendees`/`visibility`,
`google_chat_messages` gains optional `filter_`/`order_by`.

- SDK: `mcp` 1.29.1 to 2.1.1 (`FastMCP` to `MCPServer`; speaks both protocol
  eras, 2025-06-18 and 2026-07-28, via `server/discover`). Sync tools now run
  on worker threads; stdio serves one request at a time so the in-memory
  staged-op store is unaffected. `RuntimeError` still surfaces as
  model-visible tool errors (verified).
- Gmail: labels list, staged label add/remove, thread-level search.
- Drive: recency listing, inline text reads (Docs/Slides text, Sheets CSV),
  staged inline file creation.
- Sheets: staged row/column insertion. Formulas stay on `google_sheets_update`
  with USER_ENTERED + allow_formulas (Google does not guard injection; we do).
- Calendar: calendar discovery, free-text event search, staged RSVP, free-slot
  suggestions over freebusy.
- Chat: conversation search (list+filter; `spaces.search` 400s for consumer
  accounts), staged read/unread, thread-reply fix (`messageReplyOption` plus
  `thread_name` for human-created threads; old `thread_key` silently started
  new threads).
- People: own profile (new `userinfo.profile` scope), server-side contact
  search. Directory search omitted (Workspace-only, 403s on consumer accounts).
- Universal: `google_universal_search` fans one query across Drive/Gmail/
  Calendar/Contacts with per-source isolation (Chat opt-in, capped).
- Prompts: triage_inbox, prep_meeting_brief, summarize_thread, find_anything
  (instruction templates only; they call the tools above, fetch nothing).
- Deferred: generic Docs/Slides batchUpdate writers, MCP Tasks extension
  (Python SDK has no runtime yet; staged writes already work on every client),
  Resources primitive (tools cover all reads).
- New scopes (re-auth via setup.py --auth-url): `userinfo.profile`,
  `chat.users.readstate`. No scopes narrowed: full Drive/Calendar stay because
  trash/share/permissions/patch are the product.
- Rollback: pin the v2.2 tag and restart the host.

## v2.2.0 (2026-09-06) - Python 3.14 baseline

Non-breaking. Documented and CI-tested baseline moves from 3.11 to 3.14
(floor stays 3.11+, no ceiling). Zero runtime code changes: the codebase
already used `X | Y` syntax, `datetime.now(timezone.utc)`, and no asyncio
or removed stdlib. Verified with stdio `initialize` + `tools/list` smoke
on 3.14.7 and `py_compile` on 3.11.15.

- Deps re-pinned and tested on 3.14: `mcp` 1.26.0 to 1.29.1 (first v1 line
  with declared 3.14 support), `google-api-python-client` to 2.200.0,
  `google-auth` to 2.57.1, `google-auth-oauthlib` to 1.4.1,
  `google-auth-httplib2` to 0.4.2, `filelock` 3.16.1 to 3.32.5.
  `httplib2`/`pyasn1` unchanged (current). All pure-Python, no 3.14 blocks.
- CI now runs the hygiene battery on a `[3.11, 3.14]` matrix (floor + head).
- New `.python-version` pins 3.14 for contributors and `uv`/`pyenv`.
- Rollback: re-pin to the v2.1 requirements and delete `.python-version`.

## v2.1.0 (2026-09-06) - BREAKING list envelopes

All 10 list tools return `{items, next_page_token, has_more, result_count}` instead of
bare arrays (plus `result_size_estimate` on Gmail, `total_items` on People). New
`page_token`/`full` params, raised caps (Drive 1000, Gmail 500, Calendar 2500),
per-tool fields masks, truncation flags, Sheets render/input options (USER_ENTERED
default), chat thread replies, Meet config, Drive copy/update, Gmail send, calendar
patch, and 9 more read tools. See the retained compatibility inventory in
`docs/go-port-inventory.md`. Non-breaking consumers: none,
every list caller must switch to `["items"]`.

Added (13 tools, 41 to 54, no signature changes to existing tools):
- Reads: gmail thread get, gmail attachment download, people search/get, tasks get, drive permissions audit, chat members, calendar freebusy, sheets conditional formats.
- Staged writes: gmail send, calendar patch, drive copy, drive file update (rename/move).

Fixed:
- `tasks_update` uses PATCH with title/notes/due instead of destructive full-replace PUT.
- `docs_append` recomputes insert offset at apply time with `writeControl` revision lock.
- `drive_upload` pins file hash at stage, revalidates before upload; resumable chunked uploads; parent folder verified.
- `chat_send` uses server-generated message IDs and revalidates space membership; `calendar_create` validates ISO8601 timezones and stamps client iCalUIDs.

Performance: process-level credential plus discovery-doc caches, Gmail batch fan-out, per-call timeouts with bounded retries, streaming downloads.
Safety surface: `title` plus readOnly/destructive/idempotent/openWorld annotations on all tools, server instructions.
Security: atomic owner-only credential writes, locked refresh, `revoke()` covers refresh tokens, PKCE pending TTL plus cleanup, auth-code via stdin/file, redacted audit events (stage/cancel/failures now logged), state dir locked to the user.

## v1 (2026-09-06)

Initial public release. 41 tools across Gmail, Drive, Docs, Sheets, Slides, Forms, Calendar, People, Tasks, Chat, Meet, plus auth status and staged-write controls. Full-payload reads, staged-write protocol with revalidation, per-process state home via `GOOGLE_WORKSPACE_HOME`.
