<p align="center">
  <img src="https://upload.wikimedia.org/wikipedia/commons/5/5f/Google_Workspace_Logo.svg" width="480" alt="Google Workspace">
  <br />
  <strong>Full-context Google Workspace tools for MCP clients, with staged writes.</strong>
</p>

<p align="center">
  <img alt="Go 1.27.5" src="https://img.shields.io/badge/go-1.27.5-00ADD8.svg?logo=go&logoColor=white">
  <img alt="Version" src="https://img.shields.io/badge/version-v3.1.1-blue.svg?logo=git&logoColor=white">
  <a href="https://deepwiki.com/cikeyz/google-workspace-mcp"><img alt="Ask DeepWiki" src="https://deepwiki.com/badge.svg"></a>
</p>

<p align="center">
  <img alt="Gmail" title="Gmail" src="https://cdn.simpleicons.org/gmail" width="28" height="28">&nbsp;&nbsp;
  <img alt="Drive" title="Drive" src="https://cdn.simpleicons.org/googledrive" width="28" height="28">&nbsp;&nbsp;
  <img alt="Docs" title="Docs" src="https://cdn.simpleicons.org/googledocs" width="28" height="28">&nbsp;&nbsp;
  <img alt="Sheets" title="Sheets" src="https://cdn.simpleicons.org/googlesheets" width="28" height="28">&nbsp;&nbsp;
  <img alt="Slides" title="Slides" src="https://cdn.simpleicons.org/googleslides" width="28" height="28">&nbsp;&nbsp;
  <img alt="Forms" title="Forms" src="https://cdn.simpleicons.org/googleforms" width="28" height="28">&nbsp;&nbsp;
  <img alt="Calendar" title="Calendar" src="https://cdn.simpleicons.org/googlecalendar" width="28" height="28">&nbsp;&nbsp;
  <img alt="Chat" title="Chat" src="https://cdn.simpleicons.org/googlechat" width="28" height="28">&nbsp;&nbsp;
  <img alt="Meet" title="Meet" src="https://cdn.simpleicons.org/googlemeet" width="28" height="28">&nbsp;&nbsp;
  <img alt="Tasks" title="Tasks" src="https://cdn.simpleicons.org/googletasks" width="28" height="28">
</p>

<p align="center">
<a href="#why-this-server">Why this server</a> | <a href="#quick-start">Quick start</a> |
<a href="#tools">Tools</a> | <a href="#configuration">Configuration</a> |
<a href="#transport-and-security">Security</a> | <a href="#development">Development</a> |
<a href="#releases">Releases</a> | <a href="#contributing">Contributing</a>
</p>

> [!NOTE]
> v3.1.1 is the current native Go release. It removes the retired Python deployment,
> keeps the existing Workspace tool names, and adds Streamable HTTP daemon and
> stdio shim transports for local and VPS use.
>
> The Drive safety contract from v2.6 remains active. Public link sharing
> requires `anyone_with_link_acknowledged=True`, and local download filenames
> are ID-prefixed for collision safety. See [Drive hardening](docs/DRIVE-HARDENING.md).
>
> v2.1 changed all list tools from bare arrays to cursor envelopes
> (`items`, `next_page_token`, `has_more`). The Go runtime preserves those
> envelopes and the compatibility notes live in `docs/go-port-inventory.md`.
> Client-native Code Mode guidance is in
> [`docs/client-native-code-mode.md`](docs/client-native-code-mode.md).

## Why this server

Wrappers that trim API responses make agents decide on incomplete data. This
server goes the other way:

- Reads return the decision-useful resource, with a `full=True` hatch to the
  complete payload where one exists
- Cursor envelopes (`items`, `next_page_token`, `has_more`) on all 11 list
  tools, so collections of any size are walkable
- Every mutation is staged first: preview plus checks plus `operation_id`,
  then a single-use commit that revalidates, or a cancel. Approval is configurable
  with autonomous, risk-based, and strict modes.
- `google_workspace_batch_read` runs bounded read-only calls with a default limit
  of 32 calls and 8 concurrent operations.
- One env var (`GOOGLE_WORKSPACE_HOME`) points at all state, so any stdio
  MCP host can run it

No tools were removed in v2.1. Ten list shapes changed, and the cursor envelope
remains part of the v3 compatibility contract.

## What it does

Eleven Google Workspace services behind one server:

Drive v3 security and timestamp uploads: [Drive hardening and Cloud Console checklist](docs/DRIVE-HARDENING.md).

- Gmail search, reads, thread summaries, labels, attachment downloads, staged sends
- Drive search, metadata, inline text reads, recency, downloads, uploads, creates,
  folders, sharing audit, copy, move, trash, restore, shortcuts, comments,
  shared drives, change tracking, revisions, file labels, permission revocation, binary updates, revision retrieval, label edits
- Docs reads (all tabs), creates, appends, staged batch updates
- Sheets metadata, reads, updates, appends, creates, dimension inserts,
  conditional-format reads
- Slides reads, creates, staged batch updates
- Forms definitions, responses, listings
- Calendar lists, events, calendars, search, RSVP, time suggestions, patches,
  deletes, free/busy
- Contacts lists, server-side search, single reads, own profile
- Tasks lists, reads, creates, patches, deletes
- Chat spaces, search, messages, members, read-state, staged sends
- Meet spaces, reads, staged creates
- Universal cross-product search, 4 guided prompts (inbox triage, meeting brief,
  thread summary, find-anything)

## Architecture

```mermaid
flowchart LR
  Client[MCP client] --> Stdio[MCP stdio]
  Remote[MCP client or VPS caller] --> HTTP[Streamable HTTP local SDK 2025-11-25, hosted adapter 2026-07-28]
  Stdio --> Tools[90 compatibility tools + 45 hosted-only tools + batch read + approval control + 4 prompts]
  HTTP --> Tools
  Tools --> Stage[Staged-write gate]
  Stage --> Google[Google APIs]
  Tools --> State[(State home)]
  State --> Token[OAuth token + client]
  State --> Audit[Audit log]
```

The Go runtime preserves the existing tool surface and is the native deployment
path. It supports standalone stdio, a shared Streamable HTTP daemon, and a thin
stdio shim that forwards to that daemon. The repository contains only the Go
runtime and its compatibility manifest. The runtime is the sole supported
deployment path.

## Quick start

### Requirements

- Go 1.27.5 or newer
- A Google Cloud project with the 11 Workspace APIs enabled and a Desktop
  OAuth client
- An MCP client that can launch stdio

### Windows PowerShell

```powershell
git clone https://github.com/cikeyz/google-workspace-mcp.git
Set-Location google-workspace-mcp
go build -o bin/google-workspace.exe ./cmd/google-workspace
$env:GOOGLE_WORKSPACE_HOME = "$PWD\state"
.\bin\google-workspace.exe client-secret C:\path\to\client_secret.json
.\bin\google-workspace.exe auth-url
```

Open the printed URL, approve all scopes, then exchange the redirect:

```powershell
.\bin\google-workspace.exe auth-code '<paste-the-redirect-url>'
.\bin\google-workspace.exe auth-check
```

Expect `AUTHENTICATED`.

### macOS or Linux

```bash
git clone https://github.com/cikeyz/google-workspace-mcp.git
cd google-workspace-mcp
go build -o bin/google-workspace ./cmd/google-workspace
export GOOGLE_WORKSPACE_HOME="$PWD/state"
./bin/google-workspace client-secret /path/to/client_secret.json
./bin/google-workspace auth-url
./bin/google-workspace auth-code '<paste-the-redirect-url>'
./bin/google-workspace auth-check
```

### Go runtime and shared daemon

Build the native runtime after OAuth state exists in `GOOGLE_WORKSPACE_HOME`:

```powershell
go build -o bin/google-workspace.exe ./cmd/google-workspace
.\bin\google-workspace.exe version
```

Run the default standalone stdio server with `bin/google-workspace.exe`. For a
shared local daemon, set `GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN` and run
`bin/google-workspace.exe daemon`. It listens on `127.0.0.1:8765` by default. A client that must keep stdio can run
`bin/google-workspace.exe shim`, with `GOOGLE_WORKSPACE_MCP_DAEMON_URL` pointing
to the daemon's `/mcp` endpoint.

For a VPS, set `GOOGLE_WORKSPACE_MCP_DAEMON_ADDR` to the intended bind address
and set `GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN`. Non-loopback binds are rejected
without the token. Put TLS and any additional network policy in the VPS
reverse proxy. Preserve the loopback `Host` header when proxying to the daemon
or explicitly configure the upstream host expected by the SDK. A proxy that
rewrites `Host` to the public domain can receive a 403 from localhost
protection.

Testing-mode OAuth clients need weekly re-consent unless the app is verified.

## MCP client configuration

```json
{
  "mcpServers": {
    "Google Workspace": {
      "command": "C:\\path\\to\\bin\\google-workspace.exe",
      "args": [],
      "env": {
        "GOOGLE_WORKSPACE_HOME": "C:\\path\\to\\state"
      }
    }
  }
}
```

## Tools

| Tool family | Purpose | Key inputs |
|---|---|---|
| `google_gmail_search`, `google_gmail_get`, `google_gmail_thread_get`, `google_gmail_search_threads` | Search, read, thread summaries | `query`, `max_results`, `page_token`, `full`, `max_body_chars` |
| `google_gmail_labels_list`, `google_gmail_modify_labels` (staged) | Labels | `message_id`, `add_label_ids`, `remove_label_ids` |
| `google_gmail_attachment_download` | Save attachments locally | `message_id`, `attachment_id` |
| `google_gmail_send` (staged) | Send mail | `to`, `subject`, `body`, `cc`, `bcc` |
| `google_drive_search`, `google_drive_get`, `google_drive_recent` | Find and describe files | `query`, `max_results`, `page_token`, `full`, `order`, `drive_id` |
| `google_drive_read_content` | Inline text reads (Docs/Slides text, Sheets CSV) | `file_id`, `max_chars`, `start_char` |
| `google_drive_create_file` (staged), `google_drive_download`, `google_drive_upload` (staged) | Fetch and store files | `file_id`, `export_mime`, `source`, `name`, `content`, `mime_type`, `created_time`, `modified_time` |
| `google_drive_create_folder`, `google_drive_copy`, `google_drive_update` (staged) | Organize | `name`, `parent_folder_id`, `modified_time` |
| `google_drive_share`, `google_drive_permissions` | Share and audit sharing | `file_id`, `email`, `role`, `anyone_with_link_acknowledged` |
| `google_drive_trash` (staged) | Recoverable delete | `file_id` |
| `google_drive_about`, `google_drive_shared_drives`, `google_drive_changes_start`, `google_drive_changes` | Account capabilities, shared drives, change polling | `drive_id`, `page_token` |
| `google_drive_revisions`, `google_drive_file_labels`, `google_drive_comments` | Revisions, labels and comments | `file_id`, `page_token` |
| `google_drive_restore`, `google_drive_shortcut`, `google_drive_permission_remove` (staged) | Recover, link and revoke access | `file_id`, `target_file_id`, `permission_id`, acknowledgement |
| `google_drive_metadata_update`, `google_drive_comment_create`, `google_drive_comment_reply` (staged) | File metadata and discussion | `file_id`, `description`, `properties_json`, `content` |
| `google_drive_replace_content` (staged) | Replace existing binary bytes in place and create a revision | `file_id`, `source`, `replace_acknowledged`, `keep_revision_forever` |
| `google_drive_revision_download`, `google_drive_revision_pin`, `google_drive_label_modify` (staged for pin/labels) | Historical pinned binary revisions and Drive label edits | `file_id`, `revision_id`, `label_id`, `remove_label`, `field_modifications_json` |
| `google_docs_read`, `google_docs_create`, `google_docs_append` (staged) | Read and write docs | `document_id`, `title`, `text` |
| `google_docs_update` (staged) | Structural doc edits (insert, delete, replace, style) | `document_id`, `requests`, `destructive_acknowledged` |
| `google_sheets_metadata`, `google_sheets_read` | Inspect and read sheets | `spreadsheet_id`, `range_`, render options |
| `google_sheets_update`, `google_sheets_append`, `google_sheets_create` (staged) | Write cells | `spreadsheet_id`, `range_`, `values` |
| `google_sheets_insert_dimension` (staged) | Insert rows/columns | `spreadsheet_id`, `sheet_id`, `dimension`, `start_index`, `end_index` |
| `google_sheets_conditional_formats` | Read format rules | `spreadsheet_id` |
| `google_slides_get`, `google_slides_create` (staged) | Read and create decks | `presentation_id`, `title` |
| `google_slides_update` (staged) | Structural deck edits (slides, text, replace) | `presentation_id`, `requests`, `destructive_acknowledged` |
| `google_forms_list`, `google_forms_get`, `google_forms_responses` | Forms and answers | `form_id`, `page_token`, `filter_` |
| `google_calendar_list`, `google_calendar_get`, `google_calendar_search_events` | Events | `start`, `end`, `page_token`, `q`, `calendar_id` |
| `google_calendar_list_calendars` | Discover calendars | `max_results`, `page_token` |
| `google_calendar_suggest_time` | Free-slot suggestions | `time_min`, `time_max`, `duration_minutes` |
| `google_calendar_create`, `google_calendar_patch`, `google_calendar_delete`, `google_calendar_respond` (staged) | Manage events + RSVP | `summary`, `start`, `end`, `event_id`, `response` |
| `google_calendar_freebusy` | Availability windows | `time_min`, `time_max` |
| `google_people_contacts`, `google_people_search`, `google_people_search_contacts`, `google_people_get`, `google_people_profile` | Contacts + profile | `max_results`, `page_token`, `query`, `full` |
| `google_tasks_lists`, `google_tasks_list`, `google_tasks_get` | Read tasks | `tasklist_id`, `page_token`, filters |
| `google_tasks_create`, `google_tasks_update`, `google_tasks_delete` (staged) | Manage tasks | `title`, `status`, `due` |
| `google_chat_spaces`, `google_chat_search_conversations`, `google_chat_messages`, `google_chat_members` | Rooms and history | `space_name`, `page_token`, `filter_`, `query` |
| `google_chat_mark_read`, `google_chat_mark_unread` (staged) | Read-state | `space_name` |
| `google_chat_send` (staged) | Post messages | `space_name`, `text`, `thread_key`, `thread_name` |
| `google_universal_search` | Cross-product fan-out | `query`, `sources`, `max_per_source` |
| `google_workspace_batch_read` | Bounded parallel fan-out for independent read-only tools | `calls` (up to 32), `max_parallel` (up to 8) |
| `triage_inbox`, `prep_meeting_brief`, `summarize_thread`, `find_anything` (prompts) | Guided workflows | per-prompt args |
| `google_meet_create_space` (staged), `google_meet_get_space` | Meetings | `config`, `space_name` |
| `google_auth_status` | Auth health | none |
| `google_write_commit`, `google_write_cancel`, `google_write_list_staged`, `google_write_approve` | Apply, review, or approve staged writes | `operation_id`; staged mutations also accept `idempotency_key` |

## Staged-write example

Writes never apply directly. Stage, review, then commit:

```json
{ "tool": "google_docs_create", "title": "GW-TEST-doc" }
```

returns `{ "staged": true, "operation_id": "…", "preview": {…} }`, then:

```json
{ "tool": "google_write_commit", "operation_id": "…" }
```

Commits revalidate first and refuse on drift. Cancels and failures are logged
alongside commits in `logs/google-write-audit.jsonl`.

## Pagination

```text
page = google_gmail_search(query="is:unread", max_results=10)
msgs = page["items"]
while page["has_more"]:
    page = google_gmail_search(query="is:unread", max_results=10, page_token=page["next_page_token"])
    msgs += page["items"]
```

Empty results are `{"items": [], "has_more": false}`, never an error.

Pass cursors back verbatim. The server rejects malformed page tokens, invalid
page sizes, and repeated cursor responses. Drive searches with `max_results=1`
use the local REST path to avoid a hosted cursor edge case that can repeat an
item with a new token. Calendar event pages default to now through the next seven
days. Calendar searches default to the previous 30 days through the next 90
days and require a non-empty `q`.

`google_workspace_batch_read` rejects a request that exceeds its configured
call limit instead of silently dropping items. Each accepted item keeps its
own result or structured error, and the response preserves input order.

## Configuration

| Variable | Default | Purpose |
|---|---:|---|
| `GOOGLE_WORKSPACE_HOME` | `<server dir>/state` | State home: token, client secret, downloads, audit log |
| `GOOGLE_TOKEN_PATH` | `<state>/google_token.json` | OAuth token override |
| `GOOGLE_CLIENT_SECRET_PATH` | `<state>/google_client_secret.json` | OAuth client override |
| `GOOGLE_DOWNLOAD_DIR` | `<state>/downloads/google` | Download target |
| `GOOGLE_DOWNLOAD_MAX_BYTES` | `536870912` | Maximum bytes written by Drive, revision, and Gmail attachment downloads |
| `GOOGLE_UPLOAD_ROOT` | Empty | Required upload staging root. Local upload paths must resolve inside this directory |
| `GOOGLE_WORKSPACE_MCP_DAEMON_ADDR` | `127.0.0.1:8765` | Streamable HTTP daemon bind address |
| `GOOGLE_WORKSPACE_MCP_DAEMON_URL` | `http://127.0.0.1:8765/mcp` | stdio shim target |
| `GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN` | Empty | Bearer token for daemon requests. Required by default for all binds |
| `GOOGLE_WORKSPACE_MCP_ALLOW_INSECURE_LOOPBACK` | `false` | Explicitly allow an unauthenticated loopback daemon |
| `GOOGLE_WORKSPACE_MCP_TELEMETRY` | Empty | Opt-in redacted daemon protocol and latency telemetry. Use `true` to emit JSON events to stderr |
| `GOOGLE_WORKSPACE_MCP_HOSTED_SCHEMA_DISCOVERY` | `true` | Refresh hosted `tools/list` schemas before registration. Set `false` to skip discovery |
| `GOOGLE_WORKSPACE_MCP_QUOTA_REST_FALLBACK` | `false` | Explicitly allow read-only local REST fallback after hosted quota responses |
| `GOOGLE_WORKSPACE_MCP_APPROVAL_MODE` | `autonomous` | Mutation policy: `autonomous`, `risk_based`, or `strict` |
| `GOOGLE_WORKSPACE_MCP_PROFILE` | `full` | Tool exposure profile: `full`, `compact`, or `service:<name>[,<name>...]` |
| `GOOGLE_WORKSPACE_MCP_BATCH_MAX_CALLS` | `32` | Maximum calls accepted by `google_workspace_batch_read` |
| `GOOGLE_WORKSPACE_MCP_BATCH_MAX_PARALLEL` | `8` | Maximum concurrent calls accepted by `google_workspace_batch_read` |
| `GOOGLE_WORKSPACE_MCP_HOSTED_MAX_CONCURRENCY` | `16` | Maximum concurrent hosted MCP requests |
| `GOOGLE_WORKSPACE_MCP_HOSTED_CIRCUIT_THRESHOLD` | `3` | Transient hosted failures before a circuit opens |
| `GOOGLE_WORKSPACE_MCP_HOSTED_CIRCUIT_COOLDOWN` | `15s` | Hosted circuit-open cooldown |
| `GOOGLE_REDIRECT_URI` | `http://localhost:1` | OAuth redirect override |
| `GW_FIXTURE_DOC_ID` | Empty | Test fixture: readable Doc |
| `GW_FIXTURE_FORM_ID` | Empty | Test fixture: readable Form |
| `GW_FIXTURE_RANGE` | `A1:B2` | Test fixture: sheet range |

## Transport and security

Standalone mode uses stdio and opens no listening port. Daemon mode exposes
MCP Streamable HTTP for shared local or VPS use. Non-loopback daemon binds
require `GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN`.

Set `GOOGLE_WORKSPACE_MCP_TELEMETRY=true` only when diagnosing protocol usage or
server latency. Events contain transport, method category, protocol version,
lifecycle, HTTP method, status, duration, byte counts, and tool-list counts.
They exclude URLs, credentials, session identifiers, tool names, arguments, and
Workspace results.

- `state/` holds a Gmail-capable OAuth grant. Keep the directory
  user-private and never commit it (already in `.gitignore`).
- The `auth-url` flow always requests these full user-level scopes for the
  complete tool surface: `gmail.settings.basic`, `chat.spaces`,
  `chat.memberships`, `chat.users.spacesettings`, and `userinfo.email`. Run
  `auth-url` and `auth-code` again when an older token lacks them.
- Set `GOOGLE_UPLOAD_ROOT` to a dedicated user-private directory before
  enabling uploads. Upload staging rejects paths
  outside that root, non-regular files, and files over the configured limit.
- Staged writes expire after 24h, cap at 20 concurrent, and fail closed in
  cron sessions.
- Staged operation metadata is persisted in a private JSON state file beside
  the audit log. Callbacks are rehydrated from the canonical tool name after a
  restart. Successful idempotency keys remain reserved for the staging TTL so
  a retried request cannot create a duplicate mutation. The manager persists
  an in-flight marker before every remote mutation. If the process restarts
  during that window, the operation is retained as `unknown` and is never
  retried automatically.
- `GOOGLE_WORKSPACE_MCP_APPROVAL_MODE=autonomous` keeps the agent-driven
  stage-and-commit flow without a human approval step. `risk_based` pauses high
  risk operations and `strict` pauses every operation until
  `google_write_approve` is called.
- The audit log records write metadata with bodies redacted to counts and
  hashes. Treat it as sensitive.
- Testing-mode OAuth clients need weekly re-consent unless verified.

## Development

```powershell
$env:GOOGLE_WORKSPACE_HOME = "$PWD\state"
go test ./...
go vet ./...
go build -o bin/google-workspace.exe ./cmd/google-workspace
```

The Go tests are offline and do not mutate Google Workspace. Live calls require
an authenticated state home and should be run against an isolated fixture.

## Releases

The current release is [v3.1.1](docs/releases/v3.1.1.md). It is a breaking
runtime release because the supported implementation is now the Go binary. The
public tool names, OAuth state layout, and staged-write
contract remain compatible. Stdio remains available, and Streamable HTTP is
added for shared local and VPS deployments.

Release assets are platform-specific binaries with SHA-256 checksums. Download
the archive for the target platform, place `google-workspace` on `PATH`, and
set `GOOGLE_WORKSPACE_HOME` to a private state directory before authenticating.
The release process is documented in [docs/releases.md](docs/releases.md).

## Upstream and license

- Repository:
  [`cikeyz/google-workspace-mcp`](https://github.com/cikeyz/google-workspace-mcp)
- Original project: written from scratch for personal agent use, no upstream.

Released under the [MIT License](LICENSE).

## Contributing

1. Branch from `master`. Use `feat/<topic>`, `fix/<topic>`, `docs/<topic>`, or
   `chore/<topic>` and keep one focused change per pull request.
2. Use conventional commit and pull request titles such as `feat: add ...`,
   `fix: correct ...`, `docs: update ...`, or `chore: maintain ...`.
3. Complete the repository pull request template with the problem, solution,
   changelog, traceability, test results, safety impact, and any unverified
   checks.
4. Run `go test -count=1 ./...`, `go vet ./...`, `go build ./...`,
   `gofmt -l .`, and `git diff --check` before pushing.
5. Open a ready-for-review pull request. Address every review comment and
   squash-merge only after the required checks pass.
6. Do not add credentials, generated state, or AI attribution to commits or
   pull request text.

Reads are free to add. Anything mutating must fit the staged-write protocol
(stage, preview, single-use commit) and include focused Go regression coverage.

## Star History

<picture>
  <source
    media="(prefers-color-scheme: dark)"
    srcset="
      https://api.star-history.com/svg?repos=cikeyz/google-workspace-mcp&type=Date&theme=dark
    "
  />
  <source
    media="(prefers-color-scheme: light)"
    srcset="
      https://api.star-history.com/svg?repos=cikeyz/google-workspace-mcp&type=Date
    "
  />
  <img
    alt="Star History Chart"
    src="https://api.star-history.com/svg?repos=cikeyz/google-workspace-mcp&type=Date"
  />
</picture>

---

<p align="center">
  Made for agents that read everything before they act.
</p>
