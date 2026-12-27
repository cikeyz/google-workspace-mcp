# Client setup

The recommended setup uses T3 Code's centralized MCP registry. Register the
server once as `google-workspace`, then let fresh sessions in Antigravity,
OpenCode, Claude Code, and Codex discover it through T3.

Do not add a second native entry to a harness when the T3 registration is
present. Duplicate registrations create confusing tool namespaces, stale
bearers, and sessions that appear connected while calling an older process.

## T3 Code centralized registry

Use one registration with these properties:

- Name: `google-workspace`
- Endpoint: the private local `/mcp` endpoint exposed to the harness
- Authorization: a bearer reference backed by
  `GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN`
- Source of truth: T3's MCP registry, not a harness-specific config file

After changing the endpoint, bearer, or registry entry, restart T3 Code and
start a fresh agent session. Existing sessions do not reliably reload user
environment variables or registry changes.

In a new no-project session, say what you need in user terms. For example:

```text
Use the google-workspace MCP to find the latest project brief in my Drive.
```

Do not make the agent reason about a URL, port, bearer, or implementation name.

## Harnesses through T3

The four supported harnesses use the same T3 registration:

| Harness | Setup | Fresh-session rule |
| --- | --- | --- |
| Antigravity | Discover `google-workspace` from T3 | Restart T3, then open a new agent |
| OpenCode | Discover `google-workspace` from T3 | Do not add a duplicate native OpenCode entry |
| Claude Code | Discover `google-workspace` from T3 | Start a fresh Claude session after registry changes |
| Codex | Discover `google-workspace` from T3 | Use the selected provider session after restart |

The agent should see one server named `google-workspace`. If it is absent, do
not add a local workaround first. Check the T3 registry, restart T3, and retry
with a fresh no-project session.

## Private VPS and ASUS laptop

The production daemon runs as a loopback-only systemd service on the VPS. A
laptop client reaches it through a restricted SSH local forward carried by a
Cloudflare tunnel, so the server needs no public SSH port. See
[Private tunnel](private-tunnel.md) for the script and setup. The laptop still
uses the local endpoint, but the Google Workspace process and state remain on the
VPS.

Keep these boundaries intact:

- Google Workspace daemon: `127.0.0.1:8765`
- CLIProxyAPI: `127.0.0.1:8317`
- No public Google Workspace listener
- No duplicate local daemon
- No changes to the CLIProxyAPI service while repairing Workspace access

## Standalone fallback

Use standalone stdio only when T3 is unavailable or when a separate harness is
intentionally being tested. Do not use it as a second production registration.

```json
{
  "mcpServers": {
    "google-workspace": {
      "command": "C:\\path\\to\\google-workspace.exe",
      "env": {
        "GOOGLE_WORKSPACE_HOME": "C:\\path\\to\\private-state"
      }
    }
  }
}
```

For a shared daemon, point a stdio shim at the private `/mcp` endpoint and keep
the bearer outside the configuration file.

## Authentication recovery

The bearer is never stored in this repository or pasted into chat. On ASUS,
use the normal OpenSSH client with the 1Password SSH agent, then restart T3. This
needs your admin SSH login, because the tunnel key can only forward its port:

```powershell
$ErrorActionPreference = 'Stop'
$server = '<server-user>@<server>'
$dst = Join-Path $HOME '.config\google-workspace-mcp\daemon.token'
New-Item -ItemType Directory -Force (Split-Path $dst) | Out-Null
$tmp = "$dst.tmp"
$remote = "umask 077; awk -F= '/^GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN=/{print `$2; exit}' /home/ubuntu/.config/google-workspace-mcp/daemon.env"
ssh -o BatchMode=yes -o LogLevel=ERROR $server $remote |
  Set-Content -NoNewline -Encoding ascii $tmp
if ($LASTEXITCODE -ne 0 -or -not (Test-Path $tmp) -or (Get-Item $tmp).Length -ne 64) {
  Remove-Item -Force -ErrorAction SilentlyContinue $tmp
  throw 'token fetch failed'
}
Move-Item -Force $tmp $dst
icacls $dst /inheritance:r /grant:r "$($env:USERNAME):R" | Out-Null
$token = (Get-Content -Raw $dst).Trim()
if ($token.Length -ne 64) { Remove-Variable token -ErrorAction SilentlyContinue; throw 'token validation failed' }
[Environment]::SetEnvironmentVariable('GOOGLE_WORKSPACE_MCP_DAEMON_TOKEN', $token, 'User')
Remove-Variable token
```

Use the destination that your laptop's SSH config accepts. The old name `ck-vps-01`
is a deployment label, not a resolvable laptop SSH alias.

## Health checks

1. Confirm the tunnel answers on local port 8765, as described in
   [Private tunnel](private-tunnel.md#check-it). A `401` without a bearer is healthy.
2. For authentication recovery only, confirm the 1Password SSH agent is unlocked
   and serves the admin SSH key.
3. Check the user environment variable length without printing its value.
4. Restart T3 Code and start a fresh no-project session.
5. Run `google_auth_status` or a harmless Drive search.
6. For writes, inspect the staged preview, then commit or cancel deliberately.
7. Verify the staged list is empty after disposable tests.

A `401` after a token rotation usually means the session inherited an old user
environment. A missing server usually means the harness session predates the
T3 registry change. Neither problem is fixed by adding a duplicate native
configuration.
