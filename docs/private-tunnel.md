# Private tunnel for a remote daemon

This connects a Windows laptop to a Google Workspace daemon on a private server.
The daemon stays on `127.0.0.1:8765` and the server needs no public port, not
even SSH. The server side runs on Linux.

A plain SSH local forward is simpler and works on a good route. Use this setup
when the route to the server drops packets, or when port 22 should be closed.

## How it works

```text
MCP client > 127.0.0.1:8765 (HTTP/1.1 keep-alive proxy) > ssh -L (internal port)
  > 127.0.0.1:18322 (relay) > TLS-raced Cloudflare edge > Cloudflare Access
  > cloudflared on the server > sshd > 127.0.0.1:8765
```

[`ssh-tunnel.ts`](../scripts/tunnel/ssh-tunnel.ts) runs the relay, a local
HTTP/1.1 keep-alive proxy for each forward, and one or more `ssh` backends:

- Each forward reuses warm HTTP/1.1 sockets over `ssh`, avoiding the extra SSH
  channel-open round trip on every fresh local connection. Active streams (such
  as SSE) have no inactivity timeout, while idle pooled sockets close at 60 s
  (before the daemon's 2-minute idle timeout).
- Safe bodyless `GET`/`HEAD` requests retry once on a fresh socket (or healthy
  sibling backend when pooled) if a reused socket resets before any response.
  Non-idempotent requests such as `POST` are never retried automatically.
- It races the configured Cloudflare addresses using two verified TLS handshakes
  each (pinning resolved IPv4 addresses and briefly caching the winner) so
  slow-TLS edges lose the race.
- `ssh` spawns and authentication are serialized across slots. On an
  authentication or host-key error, the script halts automatic retries to avoid
  triggering server `fail2ban` lockouts.
- `ssh` treats the line as dead after about 9 seconds of silence and reconnects
  with jittered backoff. A wall-clock wake detector clears stale pooled sockets
  and reprobes backends after laptop sleep.
- It raises itself and `ssh` to high CPU priority. Task Scheduler starts tasks
  below normal by default. On a laptop at 100% CPU, that froze the tunnel long
  enough for `ssh` to give up, while the server was idle.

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

You need [Bun](https://bun.sh) and the Windows OpenSSH client. The server's
`ssh-ed25519` host key must already be in `known_hosts`, because the script never
accepts a new one.

1. Copy [`config.example.json`](../scripts/tunnel/config.example.json) to a private
   folder outside the repository and fill it in:
   - `identityFile` is the tunnel's private key. It must have no passphrase, because
     nothing can ask for one in the background.
   - `hostKeyAlias` is the server's name or address as it appears in `known_hosts`.
   - `edges` is optional. Add Cloudflare IPv4 addresses that you have measured as
     reliable. The hostname itself is always tried too.
   - Each entry in `forwards` supports optional fields: `internalPorts` (provide
     two or more loopback ports to run parallel pooled SSH tunnels for failover
     and concurrency; omit to auto-allocate one port), `probePath` (default `/`),
     `probeExpectedStatuses` (HTTP statuses accepted as healthy; defaults to
     non-5xx statuses), and `responseHeaderTimeoutMs` (default `0`, unlimited for
     streaming daemons).
2. The config holds a secret and the key has no passphrase, so let only your account
   read them. `ssh` refuses a key that other accounts can read:

   ```powershell
   icacls 'C:\path\to\config.json' /inheritance:r /grant:r "$($env:USERNAME):F"
   icacls 'C:\path\to\tunnel-key' /inheritance:r /grant:r "$($env:USERNAME):F"
   ```

3. From the repository root, register a task that starts the tunnel at sign-in:

   ```powershell
   $config = 'C:\path\to\config.json'
   $launcher = (Resolve-Path 'scripts\tunnel\run-hidden.vbs').Path
   $bun = (Get-Command bun.exe).Source
   $action = New-ScheduledTaskAction -Execute "$env:WINDIR\System32\wscript.exe" -Argument "//B //Nologo `"$launcher`" `"$bun`" `"$config`""
   $trigger = New-ScheduledTaskTrigger -AtLogOn -User $env:USERNAME
   $settings = New-ScheduledTaskSettingsSet -Priority 4 -ExecutionTimeLimit 0 -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
   Register-ScheduledTask 'Google Workspace MCP tunnel' -Action $action -Trigger $trigger -Settings $settings
   Start-ScheduledTask 'Google Workspace MCP tunnel'
   ```

   Keep `-Priority 4`. Without it, a busy laptop can delay the start by more than
   20 seconds.

## Check it

```powershell
curl.exe -s -o NUL -m 8 -w "%{http_code}" http://127.0.0.1:8765/mcp
```

`401` means the tunnel works and the daemon is asking for its bearer. `503`
means the local proxy is running, but no SSH backend has passed its readiness
check yet. `000` means the proxy itself is down. In either failure case, read
`ssh-tunnel.log` next to the config file:

- `not started`: another program, or a second copy of the script, is using the
  relay port.
- `Permission denied` or `Host key verification failed`: fix the key or
  `known_hosts`, then restart the tunnel. The script halts automatic retries on
  these errors so it does not trigger server `fail2ban` bans.
- `no Cloudflare address reachable`: the laptop is offline or port 443 is blocked.
- `Timeout, server 127.0.0.1 not responding`: the route dropped, or the process was
  starved. Confirm that `bun` and `ssh` run at high priority.

To cut off a lost laptop, delete its service token in Cloudflare and remove its key
from `authorized_keys`.
