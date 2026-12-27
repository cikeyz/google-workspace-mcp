<h1 align="center">
  <img src="https://upload.wikimedia.org/wikipedia/commons/5/5f/Google_Workspace_Logo.svg" width="360" alt="Google Workspace logo">
  <img src="docs/assets/mcp-mark.svg" width="130" alt="MCP mark">
</h1>

<p align="center">
  One agent-ready interface for Google Workspace across Gmail, Drive, Docs, Sheets, Slides, Calendar,
  Chat, Meet, Forms, Contacts, and Tasks.
</p>

<p align="center">
  <a href="https://github.com/cikeyz/google-workspace-mcp/actions/workflows/ci.yml?query=branch%3Amaster"><img alt="CI" src="https://github.com/cikeyz/google-workspace-mcp/actions/workflows/ci.yml/badge.svg?branch=master"></a>
  <a href="https://github.com/cikeyz/google-workspace-mcp/releases/latest"><img alt="Latest release" src="https://img.shields.io/github/v/release/cikeyz/google-workspace-mcp?display_name=tag&sort=semver"></a>
  <img alt="Go 1.27.5" src="https://img.shields.io/badge/go-1.27.5-00ADD8.svg?logo=go&logoColor=white">
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-MIT-2ea44f.svg"></a>
</p>

<p align="center">
  <a href="#start-here">Start here</a> |
  <a href="#what-agents-can-do">Capabilities</a> |
  <a href="docs/client-setup.md">Client setup</a> |
  <a href="SECURITY.md">Security</a> |
  <a href="docs/releases.md">Releases</a>
</p>

> [!NOTE]
> The current release is **Google Workspace MCP v3.1.1**, a native Go runtime
> with 137 tools, 4 guided prompts, staged mutations, bounded read batching,
> Streamable HTTP, and stdio compatibility. The recommended multi-client setup
> is one T3 centralized registration named `google-workspace`.

## Why use it

Google Workspace is already where the work lives. This server gives agents a
single, predictable interface for finding information, composing work across
services, and making changes safely when a change is actually intended.

- Search and read across Workspace without switching tools or applications.
- Compose Drive, Gmail, Calendar, Docs, Sheets, Slides, Chat, and Tasks in one
  workflow.
- Run independent reads in a bounded parallel batch with
  `google_workspace_batch_read`.
- Stage every mutation with a preview, validation checks, an idempotency key,
  and a single-use commit or cancel action.
- Keep the same tool names across stdio, Streamable HTTP, hosted routing, and
  local REST fallback.

## Start here

Choose one connection path. Do not register the same server twice in a harness.

| Use case | Recommended path | What the agent sees |
| --- | --- | --- |
| T3 Code with Antigravity, OpenCode, Claude Code, or Codex | T3 centralized MCP registry | `google-workspace` |
| One local process | Standalone stdio | A command that launches `google-workspace` |
| Several local or VPS clients | Private Streamable HTTP daemon | A loopback or private `/mcp` endpoint |
| Existing stdio-only host | Stdio shim to the daemon | The same tools through stdio |

For the harness-specific setup and recovery rules, read
[Client setup](docs/client-setup.md). It records the important operational
lesson from this deployment: the T3 registry is the single source of truth,
and fresh agent sessions must inherit the current bearer environment.

## What agents can do

### Workspace services

- **Gmail**: search messages and threads, read content, inspect labels and
  attachments, download files, and stage sends or label changes.
- **Drive**: search files and shared drives, read Docs, Sheets, and Slides
  content, download and upload files, manage folders, revisions, comments,
  labels, permissions, shortcuts, changes, copies, moves, and trash state.
- **Docs, Sheets, and Slides**: read documents and presentations, inspect sheet
  structure and values, and stage controlled edits, appends, creates, and
  dimension changes.
- **Calendar**: discover calendars, search and list events, inspect free or
  busy windows, suggest times, and stage event changes or responses.
- **Chat and Meet**: search spaces and conversations, read messages and
  members, inspect Meet spaces, and stage supported messages, read-state
  changes, or meeting creation.
- **Forms, Contacts, and Tasks**: read definitions and responses, search people,
  inspect profiles, and manage task lists and tasks through the staged-write
  boundary.
- **Cross-service workflows**: use `google_universal_search` or the guided
  prompts `triage_inbox`, `prep_meeting_brief`, `summarize_thread`, and
  `find_anything`.

The exact compatibility inventory is kept in
[`internal/registry/manifest.json`](internal/registry/manifest.json).

## How the server behaves

```mermaid
flowchart LR
    Client[Agent harness] --> Registry[T3 registry or local client]
    Registry --> Transport[Streamable HTTP or stdio]
    Transport --> Policy[Shared schemas, auth, safety, quota, audit]
    Policy --> Hosted[Google hosted MCP]
    Policy --> REST[Google REST fallback]
    Policy --> Stage[Staged mutation engine]
    Stage --> Google[Google Workspace APIs]
```

Every execution path goes through the same validation, authorization, safety,
and audit boundary. Reads can run immediately. Mutations produce a staged
operation first, then require a deliberate commit or cancel according to the
configured approval mode.

### Mutation modes

- `autonomous` lets an authorized agent commit after validation.
- `risk_based` pauses high-risk operations for `google_write_approve`.
- `strict` requires approval for every staged operation.

The default is `autonomous`. It still retains validation, revalidation,
idempotency protection, audit records, and explicit unknown-outcome handling.

### Read batching

`google_workspace_batch_read` accepts up to 32 independent read calls by
default and runs up to 8 at a time. Results preserve input order. A mutation
probe is rejected with a structured `APPROVAL_REQUIRED` error instead of being
silently executed.

### Pagination and responses

List tools return a cursor envelope with `items`, `next_page_token`, and
`has_more`. Pass the continuation token back unchanged. Invalid page sizes,
malformed cursors, and repeated pages fail clearly. Response projections are
concise by default, with explicit full-response options where supported.

## Quick start

### Requirements

- Go 1.27.5 or newer for a source build.
- A Google Cloud project with the Workspace APIs you intend to use enabled.
- A Desktop OAuth client for the local authentication flow.
- A private state directory that only the MCP operator can read.

### Authenticate a local build

PowerShell:

```powershell
git clone https://github.com/cikeyz/google-workspace-mcp.git
Set-Location google-workspace-mcp
go build -o bin/google-workspace.exe ./cmd/google-workspace
$env:GOOGLE_WORKSPACE_HOME = "$PWD\state"
.\bin\google-workspace.exe client-secret C:\path\to\client_secret.json
.\bin\google-workspace.exe auth-url
```

Open the printed URL, approve the requested scopes, and exchange the redirect
URL:

```powershell
.\bin\google-workspace.exe auth-code '<paste-the-redirect-url>'
.\bin\google-workspace.exe auth-check
```

The command should report `AUTHENTICATED`. Never commit `state/`, client
secrets, OAuth tokens, downloads, or audit logs.

### Run standalone stdio

```powershell
.\bin\google-workspace.exe
```

Use the stdio configuration in [Client setup](docs/client-setup.md) when a
harness launches the process itself.

### Run a private daemon

```powershell
$env:GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN = '<store-this-outside-the-repository>'
.\bin\google-workspace.exe daemon
```

The default listener is `127.0.0.1:8765`, with the MCP endpoint at
`/mcp`. Keep the listener loopback-only unless you have a private network,
separate bearer authentication, TLS at the boundary, and a deliberate threat
model. The public repository does not provide a public hosted endpoint.

To reach a daemon on a private server from a Windows laptop, see
[Private tunnel](docs/private-tunnel.md).

## Configuration

| Variable | Default | Purpose |
| --- | --- | --- |
| `GOOGLE_WORKSPACE_HOME` | `<server dir>/state` | OAuth state, downloads, and redacted audit data |
| `GOOGLE_TOKEN_PATH` | `<state>/google_token.json` | OAuth token override |
| `GOOGLE_CLIENT_SECRET_PATH` | `<state>/google_client_secret.json` | OAuth client override |
| `GOOGLE_DOWNLOAD_DIR` | `<state>/downloads/google` | Download destination |
| `GOOGLE_DOWNLOAD_MAX_BYTES` | `536870912` | Maximum download size |
| `GOOGLE_UPLOAD_ROOT` | empty | Required private root for local uploads |
| `GOOGLE_WORKSPACE_MCP_DAEMON_ADDR` | `127.0.0.1:8765` | Daemon bind address |
| `GOOGLE_WORKSPACE_MCP_DAEMON_URL` | `http://127.0.0.1:8765/mcp` | Stdio shim target |
| `GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN` | empty | Bearer for daemon requests |
| `GOOGLE_WORKSPACE_MCP_APPROVAL_MODE` | `autonomous` | `autonomous`, `risk_based`, or `strict` |
| `GOOGLE_WORKSPACE_MCP_PROFILE` | `full` | `full`, `compact`, or service-specific exposure |
| `GOOGLE_WORKSPACE_MCP_BATCH_MAX_CALLS` | `32` | Read-batch call limit |
| `GOOGLE_WORKSPACE_MCP_BATCH_MAX_PARALLEL` | `8` | Read-batch concurrency limit |
| `GOOGLE_WORKSPACE_MCP_TELEMETRY` | empty | Opt-in redacted protocol and latency events |

The full configuration reference and hosted fallback controls are described in
the source comments and the architecture documents under `docs/`.

## Security, privacy, and licensing

This project is a self-hosted client for Google APIs. The MIT License covers
the original code in this repository. It does not grant rights to Google
services, Google trademarks, user data, or third-party dependencies.

- Read [Security](SECURITY.md) before deploying with real Workspace data.
- Read [Third-party notices](THIRD_PARTY_NOTICES.md) for the Google API client,
  OAuth library, and MCP Go SDK licenses and official policy links.
- Google API access is governed by the
  [Google APIs Terms of Service](https://developers.google.com/terms), the
  [Google API Services User Data Policy](https://developers.google.com/terms/api-services-user-data-policy),
  and the
  [Google Workspace user data and developer policy](https://developers.google.com/workspace/workspace-api-user-data-developer-policy).

The default full tool surface requests broad user-level scopes because it is
designed to cover all listed Workspace services. Operators should disclose the
data access clearly, keep credentials private, use the minimum scope set for
their deployment, and re-authorize when the requested scope set changes.

## Development

```powershell
go test -count=1 ./...
go vet ./...
go mod verify
gofmt -l .
git diff --check
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
go build -o bin/google-workspace.exe ./cmd/google-workspace
```

The tests are offline and do not mutate Workspace. Live checks belong in an
isolated fixture and must leave staged operations canceled or committed only
when explicitly intended.

## Releases

The current release is [Google Workspace MCP v3.1.1](docs/releases/v3.1.1.md).
Release archives target Windows amd64, Linux amd64 and arm64, and macOS amd64
and arm64. Each archive includes the binary, README, license, third-party
notices, and SHA-256 checksum.

See [the release process](docs/releases.md) for tag, validation, and packaging
conventions.

## Contributing

Use one focused branch and one focused pull request. Branch names follow
`feat/<topic>`, `fix/<topic>`, `docs/<topic>`, or `chore/<topic>`. Commit and PR
titles use conventional prefixes such as `feat:`, `fix:`, `docs:`, and `chore:`.

Before pushing, run the checks in the pull request template. Do not commit
credentials, generated state, downloaded Workspace data, or AI attribution.

## License

Original repository code is released under the [MIT License](LICENSE). See
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) for dependency and service
terms.

<p align="center">
  <img alt="Star History Chart" src="https://api.star-history.com/svg?repos=cikeyz/google-workspace-mcp&type=Date&theme=dark" />
</p>
