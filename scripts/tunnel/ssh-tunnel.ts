// Keeps SSH local forwards to a private server alive through a Cloudflare tunnel. Windows only, runs on Bun.
// ssh > 127.0.0.1:<relayPort> (relay below) > Cloudflare Access > cloudflared > sshd. Setup: docs/private-tunnel.md
import { appendFileSync, readFileSync, renameSync, statSync } from 'node:fs'
import net from 'node:net'
import os from 'node:os'
import { dirname, join, resolve } from 'node:path'

type Config = {
  host: string
  accessClientId: string
  accessClientSecret: string
  sshUser: string
  hostKeyAlias: string
  identityFile: string
  relayPort: number
  forwards: { name: string; localPort: number; remotePort: number }[]
  edges?: string[]
}

const configFile = process.argv[2]
if (!configFile) throw new Error('usage: bun ssh-tunnel.ts <config.json>')
const dir = dirname(resolve(configFile))
const config = JSON.parse(readFileSync(configFile, 'utf8')) as Config
// DNS can hand out an address on a lossy route, so any extra Cloudflare addresses are raced against it.
const edges = [...(config.edges ?? []), config.host]

// Task Scheduler starts this below normal, where a busy CPU froze it for 10 s and ssh gave up. It uses under 0.1% CPU.
function raisePriority(pid: number) {
  try { os.setPriority(pid, os.constants.priority.PRIORITY_HIGH) } catch (error) { log(`priority of ${pid} not raised: ${error}`) }
}

const logFile = join(dir, 'ssh-tunnel.log')
function log(message: string) {
  try {
    if (statSync(logFile, { throwIfNoEntry: false })?.size! > 256 * 1024) renameSync(logFile, `${logFile}.1`)
    appendFileSync(logFile, `${new Date().toLocaleString('sv-SE')} ${message}\n`)
  } catch {} // a locked log must never take the tunnels down
}

function connectOnce(host: string) {
  return new Promise<void>((resolve, reject) => {
    const socket = net.connect({ host, port: 443, family: 4 })
    socket.setTimeout(3000, () => socket.destroy(new Error('timeout')))
    socket.once('connect', () => { socket.destroy(); resolve() })
    socket.once('error', reject)
  })
}

// Three connects in a row: a route that drops packets loses the race by itself.
function pickEdge() {
  return Promise.any(edges.map(async host => {
    for (let i = 0; i < 3; i++) await connectOnce(host)
    return host
  }))
}

// Bun checks the certificate against the URL's host, so the address is swapped here, below TLS.
const swap = net.createServer(local => {
  local.on('error', () => local.destroy())
  local.once('data', async () => {
    try {
      const edge = await pickEdge()
      if (local.destroyed) return
      const remote = net.connect({ host: edge, port: 443, family: 4 })
      remote.setNoDelay(true)
      remote.on('error', () => local.destroy())
      remote.on('close', () => local.destroy())
      local.on('close', () => remote.destroy())
      remote.once('connect', () => {
        log(`relay: using ${edge}`)
        local.write('HTTP/1.1 200 OK\r\n\r\n')
        local.pipe(remote).pipe(local)
      })
    } catch {
      log('relay: no Cloudflare address reachable (offline?)')
      local.destroy()
    }
  })
})

const relay = net.createServer({ pauseOnConnect: true }, local => {
  local.setNoDelay(true)
  local.on('error', () => local.destroy())
  const ws = new WebSocket(`wss://${config.host}/`, {
    headers: { 'CF-Access-Client-Id': config.accessClientId, 'CF-Access-Client-Secret': config.accessClientSecret },
    proxy: `http://127.0.0.1:${(swap.address() as net.AddressInfo).port}`,
  } as any)
  ws.binaryType = 'arraybuffer'
  const giveUp = setTimeout(() => { log('relay: no answer in 10s'); ws.close(); local.destroy() }, 10_000)
  ws.onopen = () => {
    clearTimeout(giveUp)
    local.on('data', chunk => {
      ws.send(chunk)
      if (ws.bufferedAmount < 1 << 20) return
      local.pause()
      const drain = setInterval(() => {
        if (ws.bufferedAmount < 1 << 18 || ws.readyState !== WebSocket.OPEN) { clearInterval(drain); local.resume() }
      }, 5)
    })
    local.resume()
  }
  ws.onmessage = event => { local.write(new Uint8Array(event.data as ArrayBuffer)) }
  ws.onerror = event => log(`relay: ${(event as ErrorEvent).message ?? 'error'}`)
  ws.onclose = event => { clearTimeout(giveUp); log(`relay: closed, code ${event.code}`); local.destroy() }
  local.on('close', () => ws.close())
})

async function keepTunnel({ name, localPort, remotePort }: Config['forwards'][number]) {
  for (let failures = 0; ;) {
    const started = Date.now()
    const ssh = Bun.spawn([
      join(process.env.WINDIR!, 'System32/OpenSSH/ssh.exe'), '-F', 'NUL', '-NT', '-p', String(config.relayPort),
      ...[
        'BatchMode=yes', 'IdentitiesOnly=yes', 'IdentityAgent=none', 'StrictHostKeyChecking=yes',
        `HostKeyAlias=${config.hostKeyAlias}`, 'HostKeyAlgorithms=ssh-ed25519', 'Compression=no', 'ExitOnForwardFailure=yes',
        'ConnectTimeout=12', 'ServerAliveInterval=3', 'ServerAliveCountMax=3',
      ].flatMap(option => ['-o', option]),
      '-i', config.identityFile, '-L', `127.0.0.1:${localPort}:127.0.0.1:${remotePort}`, `${config.sshUser}@127.0.0.1`,
    ], { stdin: 'ignore', stdout: 'ignore', stderr: 'pipe', windowsHide: true })
    raisePriority(ssh.pid)
    log(`${name}: ssh ${ssh.pid} started`)
    const reason = (await new Response(ssh.stderr).text()).trim().replace(/\s+/g, ' ').slice(-300)
    const code = await ssh.exited
    failures = Date.now() - started > 30_000 ? 0 : failures + 1
    // Wrong key or host key will not fix itself, so slow right down.
    const wait = /Permission denied|Host key verification failed|IDENTIFICATION HAS CHANGED/.test(reason) ? 300_000 : Math.min(500 * 2 ** failures, 10_000)
    log(`${name}: ssh ${ssh.pid} ended code ${code} after ${Math.round((Date.now() - started) / 1000)}s, retry in ${wait / 1000}s. ${reason}`)
    await Bun.sleep(wait)
  }
}

// The fixed relay port doubles as the single-instance lock.
relay.on('error', error => { log(`not started: ${error.message}`); process.exit(1) })
raisePriority(process.pid)
swap.listen(0, '127.0.0.1', () => {
  relay.listen(config.relayPort, '127.0.0.1', () => {
    log(`supervisor ${process.pid} started`)
    for (const forward of config.forwards) keepTunnel(forward)
  })
})
