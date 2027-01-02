# Private tunnel for a remote daemon

This connects a Windows laptop to a Google Workspace daemon on a private server.
The daemon stays on `127.0.0.1:8765` and the server needs no public port, not
even SSH. The server side runs on Linux.

A plain SSH local forward is simpler and works on a good route. Use this setup
when the route to the server drops packets, or when port 22 should be closed.

## How it works

```text
MCP client > 127.0.0.1:8765 (HTTP/1.1 keep-alive proxy)
  > in-process SSH lane(s) > TLS-raced Cloudflare edge > Cloudflare Access
  > cloudflared on the server > sshd > 127.0.0.1:8765
```

[`cmd/ssh-tunnel`](../cmd/ssh-tunnel/main.go) (backed by [`internal/tunnel`](../internal/tunnel/))
compiles to a single Windows executable (`-ldflags="-s -w -H=windowsgui"`) with
no console window, no Bun runtime, and no `ssh.exe` child processes. It runs the
local HTTP/1.1 keep-alive proxies, in-process SSH lanes, and a raw TCP relay on
`relayPort`:

- Each forward reuses warm HTTP/1.1 sockets over in-process SSH (`golang.org/x/crypto/ssh`),
  avoiding the extra SSH channel-open round trip on every fresh local connection.
  Active streams (such as SSE) flush immediately with no inactivity timeout, while
  idle pooled sockets close at 60 s (before the daemon's 2-minute idle timeout).
- Safe bodyless `GET`/`HEAD` requests retry once on a fresh connection (or healthy
  sibling lane when pooled) if a request fails before headers. Non-idempotent
  requests such as `POST` are never retried automatically.
- It races the configured Cloudflare addresses using two verified TLS handshakes
  each (pinning resolved IPv4 addresses and briefly caching the winner) so
  slow-TLS edges lose the race.
- SSH authentication is serialized across lanes and verified against OpenSSH
  `known_hosts` (`ssh-ed25519`). On an authentication or host-key error, the
  tunnel halts automatic retries to avoid triggering server `fail2ban` lockouts.
- In-process SSH keepalives run every 3 seconds (closing after 9 seconds without
  a reply) and reconnect with jittered backoff. A wall-clock wake detector clears
  stale pooled sockets and reprobes lanes after laptop sleep.
- On Windows it raises itself to `HIGH_PRIORITY_CLASS`. Task Scheduler starts
  tasks below normal by default; on a laptop at 100% CPU, low priority can starve
  keepalives while the server is idle.

A Bun/TypeScript fallback remains in [`scripts/tunnel/ssh-tunnel.ts`](../scripts/tunnel/ssh-tunnel.ts).

## Server

1. Create a Cloudflare tunnel and give it a hostname.
2. Add a Cloudflare Access application for that hostname. Its only policy should
   be `Service Auth`, for one service token.
3. Route the hostname to SSH, and make `cloudflared` check the Access token too:

   ```yaml
   tunnel: <tunnel-id>
   credentials-file: /home/<server-user>/.cloudflared/<tunnel-id>.json
   ingress:
     - hostname: <tunnel-hostname>
       service: ssh://127.0.0.1:22
       originRequest:
         access:
           required: true
           teamName: <team-name>
           audTag:
             - <access-application-audience-tag>
     - service: http_status:404
   ```

4. Add a separate SSH key for the tunnel to `~/.ssh/authorized_keys`. Limit it to
   the one port it needs:

   ```text
   restrict,port-forwarding,permitopen="127.0.0.1:8765" ssh-ed25519 <public-key>
   ```

5. Run `cloudflared` as a service that starts at boot. If you then close port 22,
   first confirm the tunnel works and that you have another way in.

## Laptop

You only need Go (to build the binary once). The server's `ssh-ed25519` host key
must already be in `~/.ssh/known_hosts` (or set `knownHostsFile` in the config),
because the tunnel never accepts an unknown host key.

1. Build the silent Windows binary from the repository root:

   ```powershell
   go build -ldflags="-s -w -H=windowsgui" -o C:\path\to\ssh-tunnel.exe ./cmd/ssh-tunnel
   ```

2. Copy [`config.example.json`](../scripts/tunnel/config.example.json) to a private
   folder outside the repository and fill it in:
   - `identityFile` is the tunnel's private key. It must have no passphrase, because
     nothing can ask for one in the background.
   - `hostKeyAlias` is the server's name or address as it appears in `known_hosts`.
   - `edges` is optional. Add Cloudflare IPv4 addresses that you have measured as
     reliable. The hostname itself is always tried too.
   - Each entry in `forwards` supports optional fields: `poolSize` (set to `2` or
     more for parallel in-process SSH lanes with failover and concurrency; default
     `1`), `probePath` (default `/`), `probeExpectedStatuses` (HTTP statuses
     accepted as healthy; defaults to non-5xx `200`-`499`),
     `responseHeaderTimeoutMs` (default `0`, unlimited for streaming daemons),
     and optional `fileBridge` for transparent local file downloads and uploads
     on the Google Workspace forward:

     ```json
     {
       "name": "GoogleWorkspace",
       "localPort": 8765,
       "remotePort": 8765,
       "poolSize": 2,
       "fileBridge": {
         "enabled": true,
         "downloadDir": "C:\\Users\\<you>\\Downloads\\google-workspace",
         "uploadRoots": ["C:\\Users\\<you>\\Documents"],
         "maxDownloadMiB": 512,
         "maxUploadMiB": 64
       }
     }
     ```

     When `fileBridge.enabled` is true, `google_drive_download`,
     `google_drive_revision_download`, and `google_gmail_attachment_download`
     stream directly to `downloadDir` (with HTTP `Range` resume and zero server
     disk spooling) and return the local path. `google_drive_upload` and
     `google_drive_replace_content` authenticate the bearer token before reading
     any file inside `uploadRoots`, stream the file into an immutable server
     blob in one request, and keep staging/approval/commit unchanged. Setting
     `poolSize: 2` keeps MCP JSON-RPC calls responsive during large transfers.
3. The config holds a secret and the key has no passphrase, so let only your account
   and SYSTEM read them:

   ```powershell
   icacls 'C:\path\to\config.json' /inheritance:r /grant:r "$($env:USERNAME):F" "SYSTEM:F"
   icacls 'C:\path\to\tunnel-key' /inheritance:r /grant:r "$($env:USERNAME):F" "SYSTEM:F"
   ```

4. Register a scheduled task that starts the binary directly at sign-in (no
   wrapper script needed):

   ```powershell
   $exe = 'C:\path\to\ssh-tunnel.exe'
   $config = 'C:\path\to\config.json'
   $action = New-ScheduledTaskAction -Execute $exe -Argument "`"$config`""
   $trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
   $settings = New-ScheduledTaskSettingsSet -Priority 4 -ExecutionTimeLimit 0 -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1)
   Register-ScheduledTask 'Google Workspace MCP tunnel' -Action $action -Trigger $trigger -Settings $settings
   Start-ScheduledTask 'Google Workspace MCP tunnel'
   ```

   Keep `-Priority 4`. Without it, a busy laptop can delay startup.

## Check it

```powershell
curl.exe -s -o NUL -m 8 -w "%{http_code}" http://127.0.0.1:8765/mcp
```

`401` means the tunnel works and the daemon is asking for its bearer. `503`
means the local proxy is running, but no SSH lane has passed its readiness
check yet. `000` means the proxy itself is down. In either failure case, read
`ssh-tunnel.log` next to the config file (or set `TUNNEL_LOG_FILE` to override
its location; `TUNNEL_NO_RAISE_PRIORITY=1` disables high priority for testing):

- `not started`: bad config/key/`known_hosts`, or another copy is already bound
  to `relayPort` or a forward's `localPort`.
- `FATAL auth or host-key error`: fix the SSH key or `known_hosts` entry, then
  restart the tunnel. The binary halts automatic SSH retries on these errors so
  it does not trigger server `fail2ban` bans.
- `no Cloudflare edge reachable`: the laptop is offline or port 443 is blocked.
- `keepalive timed out` or `ssh connect failed`: the route dropped, or the
  process was starved. Confirm `ssh-tunnel.exe` is running at high priority.

To cut off a lost laptop, delete its service token in Cloudflare and remove its key
from `authorized_keys`.
