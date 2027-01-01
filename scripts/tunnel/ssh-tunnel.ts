// Keeps SSH local forwards to a private server alive behind a local HTTP/1.1 keep-alive proxy. Windows only, runs on Bun.
// Client > local HTTP proxy > pooled ssh -L > 127.0.0.1:<relayPort> (relay) > TLS-raced Cloudflare edge > cloudflared > sshd.
// Setup: docs/private-tunnel.md
import { lookup } from 'node:dns/promises'
import { appendFileSync, readFileSync, renameSync, statSync } from 'node:fs'
import http from 'node:http'
import net from 'node:net'
import os from 'node:os'
import { dirname, join, resolve } from 'node:path'
import tls from 'node:tls'

export type ForwardConfig = {
  name: string
  localPort: number
  remotePort: number
  internalPorts?: number[]
  probePath?: string
  probeExpectedStatuses?: number[]
  responseHeaderTimeoutMs?: number
}

export type Config = {
  host: string
  accessClientId: string
  accessClientSecret: string
  sshUser: string
  hostKeyAlias: string
  identityFile: string
  relayPort: number
  forwards: ForwardConfig[]
  edges?: string[]
}

export type ServiceSpec = {
  name: string
  publicPort: number
  remotePort: number
  internalPorts: number[]
  probePath: string
  probeExpectedStatuses?: number[]
  responseHeaderTimeoutMs: number
}

export type BackendState = {
  id: string
  port: number
  generation: number
  ready: boolean
  inFlight: number
  agent: http.Agent
  invalidate: () => void
}

export type ProxyHandle = {
  server: http.Server
  port: number
  close: () => Promise<void>
}

export type EdgeRaceOptions = {
  edges: string[]
  servername: string
  handshakes?: number
  deadlineMs?: number
  cacheTtlMs?: number
  rejectUnauthorized?: boolean
  log?: (msg: string) => void
}

export type ListeningPidsResult =
  | { status: 'free' }
  | { status: 'occupied'; pids: number[] }
  | { status: 'unknown'; reason: string }

type FlowControlledWebSocket = WebSocket & {
  pause?: () => void
  resume?: () => void
}

const HOP_BY_HOP = new Set([
  'connection',
  'keep-alive',
  'proxy-authenticate',
  'proxy-authorization',
  'te',
  'trailer',
  'transfer-encoding',
  'upgrade',
])

const UPGRADE_STRIP = new Set([
  'proxy-authorization',
  'proxy-connection',
  'keep-alive',
  'te',
  'trailer',
  'transfer-encoding',
])

const AUTH_ERROR_RE = /Permission denied|Host key verification failed|IDENTIFICATION HAS CHANGED/
const RETRIABLE_CODES = new Set(['ECONNRESET', 'EPIPE', 'ERR_SOCKET_CLOSED'])
const CONNECT_FAILURE_CODES = new Set(['ECONNREFUSED', 'ECONNRESET'])

const PORT_CHECK_TIMEOUT_MS = 3000
const BIND_DEADLINE_MS = 18_000
const PID_POLL_INTERVAL_MS = 500
const PROBE_RETRY_MS = 1500
const HEALTH_INTERVAL_MS = 60_000
const HEALTH_RETRY_MS = 2000
const PROBE_BODY_DRAIN_MS = 2000
const UPGRADE_HANDSHAKE_TIMEOUT_MS = 10_000
const UPGRADE_HALF_CLOSE_WATCHDOG_MS = 5000
const SWAP_HEADER_CAP = 8192
const SWAP_HEADER_TIMEOUT_MS = 5000
const SWAP_CONNECT_TIMEOUT_MS = 5000
const SWAP_PREMATURE_CLOSE_MS = 2000
const RELAY_DRAIN_DEADLINE_MS = 15_000
const RELAY_LOCAL_BUFFER_CAP = 16 << 20

// Track explicit idle timers per pooled socket because Bun retains socket.setTimeout across reuse.
const idleTimers = new WeakMap<net.Socket, ReturnType<typeof setTimeout>>()
const activeChildren = new Set<Bun.Subprocess>()
let cleanupHandlersInstalled = false

function clearIdleTimer(socket: net.Socket) {
  const timer = idleTimers.get(socket)
  if (timer) {
    clearTimeout(timer)
    idleTimers.delete(socket)
  }
}

function scheduleIdleTimer(socket: net.Socket, idleMs: number) {
  clearIdleTimer(socket)
  if (socket.destroyed || idleMs <= 0) return
  const timer = setTimeout(() => {
    idleTimers.delete(socket)
    if (!socket.destroyed) socket.destroy()
  }, idleMs)
  timer.unref?.()
  idleTimers.set(socket, timer)
}

export function createBackendAgent(
  idleSocketTimeoutMs = 60_000,
  options: { maxSockets?: number; maxFreeSockets?: number } = {},
): http.Agent {
  const agent = new http.Agent({
    keepAlive: true,
    keepAliveMsecs: 15_000,
    scheduling: 'lifo',
    maxFreeSockets: options.maxFreeSockets ?? 4,
    maxSockets: options.maxSockets ?? 64,
  })
  const hookedSockets = new WeakSet<net.Socket>()
  agent.on('free', (socket: net.Socket) => {
    scheduleIdleTimer(socket, idleSocketTimeoutMs)
    if (hookedSockets.has(socket)) return
    hookedSockets.add(socket)
    socket.once('close', () => clearIdleTimer(socket))
  })
  return agent
}

function hasFreeSockets(agent: http.Agent): boolean {
  const map = agent.freeSockets as Record<string, net.Socket[] | undefined>
  for (const list of Object.values(map)) {
    if (list && list.length > 0) return true
  }
  return false
}

function windowsDir(): string {
  return process.env.WINDIR || process.env.SystemRoot || 'C:\\Windows'
}

function cleanupChildren() {
  for (const child of activeChildren) {
    try {
      child.kill()
    } catch {}
  }
  activeChildren.clear()
}

function installCleanupHandlers(log: (message: string) => void) {
  if (cleanupHandlersInstalled) return
  cleanupHandlersInstalled = true
  const shutdown = (signal: string) => {
    try {
      log(`shutting down (${signal}); terminating ${activeChildren.size} ssh child(ren)`)
    } catch {}
    cleanupChildren()
    process.exit(0)
  }
  process.once('SIGINT', () => shutdown('SIGINT'))
  process.once('SIGTERM', () => shutdown('SIGTERM'))
  process.once('SIGHUP', () => shutdown('SIGHUP'))
  process.once('uncaughtException', error => {
    try {
      log(`uncaughtException: ${error instanceof Error ? (error.stack ?? error.message) : String(error)}`)
    } catch {}
    cleanupChildren()
    process.exit(1)
  })
  process.once('unhandledRejection', reason => {
    try {
      log(`unhandledRejection: ${reason instanceof Error ? (reason.stack ?? reason.message) : String(reason)}`)
    } catch {}
    cleanupChildren()
    process.exit(1)
  })
}

async function runProcessWithTimeout(command: string[], timeoutMs: number): Promise<{ text: string; code: number } | null> {
  try {
    const proc = Bun.spawn(command, {
      stdin: 'ignore',
      stdout: 'pipe',
      stderr: 'ignore',
      windowsHide: true,
    })
    let timer: ReturnType<typeof setTimeout> | null = null
    const timedOut = new Promise<null>(resolvePromise => {
      timer = setTimeout(() => {
        try {
          proc.kill()
        } catch {}
        resolvePromise(null)
      }, timeoutMs)
      timer.unref?.()
    })
    const completed = Promise.all([new Response(proc.stdout).text(), proc.exited])
      .then(([text, code]) => ({ text, code }))
      .catch(() => null)
    const result = await Promise.race([completed, timedOut])
    if (timer) clearTimeout(timer)
    return result
  } catch {
    return null
  }
}

export async function findListeningPids(port: number): Promise<ListeningPidsResult> {
  const netstat = join(windowsDir(), 'System32', 'netstat.exe')
  const result = await runProcessWithTimeout([netstat, '-ano', '-p', 'tcp'], PORT_CHECK_TIMEOUT_MS)
  if (!result) return { status: 'unknown', reason: 'netstat failed or timed out' }
  if (result.code !== 0) return { status: 'unknown', reason: `netstat exited with code ${result.code}` }
  const pids = new Set<number>()
  for (const line of result.text.split(/\r?\n/)) {
    const cols = line.trim().split(/\s+/)
    if (cols.length < 5) continue
    if (cols[0].toUpperCase() !== 'TCP') continue
    const local = cols[1]
    const foreign = cols[2]
    if (!local.endsWith(`:${port}`)) continue
    if (foreign !== '0.0.0.0:0' && foreign !== '[::]:0') continue
    const pid = Number(cols[cols.length - 1])
    if (Number.isInteger(pid) && pid > 0) pids.add(pid)
  }
  if (pids.size === 0) return { status: 'free' }
  return { status: 'occupied', pids: Array.from(pids) }
}

export function parseWindowsCommandLine(commandLine: string): string[] {
  const args: string[] = []
  let current = ''
  let inQuotes = false
  let tokenStarted = false
  for (let i = 0; i < commandLine.length; i++) {
    const ch = commandLine[i]
    if (ch === '"') {
      tokenStarted = true
      if (inQuotes && commandLine[i + 1] === '"') {
        current += '"'
        i++
      } else {
        inQuotes = !inQuotes
      }
      continue
    }
    if (!inQuotes && /\s/.test(ch)) {
      if (tokenStarted) {
        args.push(current)
        current = ''
        tokenStarted = false
      }
      continue
    }
    tokenStarted = true
    current += ch
  }
  if (tokenStarted) args.push(current)
  return args
}

export function matchesOrphanedTunnelCommandLine(
  commandLine: string,
  expected: {
    relayPort: number
    internalPort: number
    remotePort: number
    identityFile: string
    sshUser: string
  },
): boolean {
  const args = parseWindowsCommandLine(commandLine)
  if (args.length < 2) return false
  const wantPort = String(expected.relayPort)
  const wantForward = `127.0.0.1:${expected.internalPort}:127.0.0.1:${expected.remotePort}`
  const wantIdentity = resolve(expected.identityFile).toLowerCase()
  const wantTarget = `${expected.sshUser}@127.0.0.1`

  let matchedPort = false
  let matchedForward = false
  let matchedIdentity = false
  let matchedTarget = false

  for (let i = 1; i < args.length; i++) {
    const arg = args[i]
    const next = args[i + 1]
    if (arg === '-p' && next !== undefined) {
      if (next === wantPort) matchedPort = true
      i++
      continue
    }
    if (arg === '-L' && next !== undefined) {
      if (next === wantForward) matchedForward = true
      i++
      continue
    }
    if (arg === '-i' && next !== undefined) {
      if (resolve(next).toLowerCase() === wantIdentity) matchedIdentity = true
      i++
      continue
    }
    if (arg === '-F' || arg === '-o') {
      i++
      continue
    }
    if (arg === wantTarget) matchedTarget = true
  }

  return matchedPort && matchedForward && matchedIdentity && matchedTarget
}

async function isOrphanedTunnelSsh(
  pid: number,
  expected: {
    relayPort: number
    internalPort: number
    remotePort: number
    identityFile: string
    sshUser: string
  },
): Promise<boolean> {
  const powershell = join(windowsDir(), 'System32', 'WindowsPowerShell', 'v1.0', 'powershell.exe')
  const script = `$p = Get-CimInstance Win32_Process -Filter 'ProcessId=${pid}'; if ($p -and $p.Name -ieq 'ssh.exe' -and $p.CommandLine) { [Console]::Out.Write($p.CommandLine) }`
  const result = await runProcessWithTimeout([powershell, '-NoProfile', '-NonInteractive', '-Command', script], 8000)
  if (!result || result.code !== 0) return false
  const commandLine = result.text.trim()
  if (!commandLine) return false
  return matchesOrphanedTunnelCommandLine(commandLine, expected)
}

function stripHopByHopHeaders(
  headers: http.IncomingHttpHeaders,
  options: { preserveContentLength: boolean },
): http.OutgoingHttpHeaders {
  const extraStrip = new Set<string>()
  const conn = headers.connection
  if (conn) {
    const raw = Array.isArray(conn) ? conn.join(',') : conn
    for (const token of raw.split(',')) {
      const name = token.trim().toLowerCase()
      if (name) extraStrip.add(name)
    }
  }

  const out: http.OutgoingHttpHeaders = {}
  const hasTransferEncoding = headers['transfer-encoding'] !== undefined
  for (const [key, value] of Object.entries(headers)) {
    if (value === undefined) continue
    const lower = key.toLowerCase()
    if (HOP_BY_HOP.has(lower) || extraStrip.has(lower)) continue
    if (lower === 'content-length') {
      if (!options.preserveContentLength || hasTransferEncoding) continue
      const single = Array.isArray(value) ? value[0] : value
      if (!/^\d+$/.test(single.trim())) continue
      out[lower] = single.trim()
      continue
    }
    out[lower] = value
  }
  return out
}

function isSafeBodylessRequest(req: http.IncomingMessage): boolean {
  if (req.method !== 'GET' && req.method !== 'HEAD') return false
  if (req.headers['transfer-encoding'] !== undefined) return false
  const cl = req.headers['content-length']
  if (cl === undefined) return true
  const raw = Array.isArray(cl) ? cl[0] : cl
  return raw.trim() === '0'
}

function isReusedResetError(error: NodeJS.ErrnoException, upReq: http.ClientRequest): boolean {
  if (!upReq.reusedSocket) return false
  if (error.code && RETRIABLE_CODES.has(error.code)) return true
  return /socket hang up/i.test(error.message)
}

function pickBackend(backends: BackendState[], excludeId?: string): BackendState | null {
  const ready = backends.filter(b => b.ready)
  if (ready.length === 0) return null
  const pool = excludeId && ready.length > 1 ? ready.filter(b => b.id !== excludeId) : ready
  let best = pool[0]
  let bestWarm = hasFreeSockets(best.agent)
  for (let i = 1; i < pool.length; i++) {
    const cand = pool[i]
    const candWarm = hasFreeSockets(cand.agent)
    if (cand.inFlight < best.inFlight || (cand.inFlight === best.inFlight && candWarm && !bestWarm)) {
      best = cand
      bestWarm = candWarm
    }
  }
  return best
}

function buildRawUpgradeRequest(req: http.IncomingMessage): string {
  const conn = req.headers.connection
  const nominated = new Set<string>()
  if (conn) {
    const raw = Array.isArray(conn) ? conn.join(',') : conn
    for (const token of raw.split(',')) {
      const name = token.trim().toLowerCase()
      if (name && name !== 'upgrade') nominated.add(name)
    }
  }
  const lines = [`${req.method ?? 'GET'} ${req.url ?? '/'} HTTP/${req.httpVersion || '1.1'}`, 'Connection: Upgrade']
  for (let i = 0; i < req.rawHeaders.length; i += 2) {
    const key = req.rawHeaders[i]
    const value = req.rawHeaders[i + 1]
    const lower = key.toLowerCase()
    if (lower === 'connection') continue
    if (UPGRADE_STRIP.has(lower) || nominated.has(lower)) continue
    lines.push(`${key}: ${value}`)
  }
  return `${lines.join('\r\n')}\r\n\r\n`
}

function validatePort(port: number, label: string) {
  if (!Number.isInteger(port) || port < 1 || port > 65535) {
    throw new Error(`invalid ${label}: ${port}`)
  }
}

export function resolveServiceSpecs(config: Config): ServiceSpec[] {
  validatePort(config.relayPort, 'relayPort')
  if (!Array.isArray(config.forwards) || config.forwards.length === 0) {
    throw new Error('config.forwards must be a non-empty array')
  }

  const usedPorts = new Set<number>([config.relayPort])
  for (const fwd of config.forwards) {
    validatePort(fwd.localPort, `${fwd.name}.localPort`)
    validatePort(fwd.remotePort, `${fwd.name}.remotePort`)
    if (usedPorts.has(fwd.localPort)) throw new Error(`duplicate local port ${fwd.localPort}`)
    usedPorts.add(fwd.localPort)
    if (fwd.internalPorts) {
      if (fwd.internalPorts.length === 0) throw new Error(`${fwd.name}.internalPorts must not be empty`)
      for (const port of fwd.internalPorts) {
        validatePort(port, `${fwd.name}.internalPorts`)
        if (usedPorts.has(port)) throw new Error(`duplicate internal port ${port}`)
        usedPorts.add(port)
      }
    }
  }

  // Deterministic internal loopback ports keep startup orphan recovery consistent when omitted from config.
  let nextAutoPort = config.relayPort + 100
  if (nextAutoPort > 60_000) nextAutoPort = 18_400

  const allocateAutoPort = (): number => {
    for (let tried = 0; tried < 40_000; tried++) {
      const candidate = nextAutoPort
      nextAutoPort = nextAutoPort >= 65_000 ? 18_400 : nextAutoPort + 1
      if (!usedPorts.has(candidate)) {
        usedPorts.add(candidate)
        return candidate
      }
    }
    throw new Error('unable to allocate internal loopback port')
  }

  return config.forwards.map(fwd => ({
    name: fwd.name,
    publicPort: fwd.localPort,
    remotePort: fwd.remotePort,
    internalPorts: fwd.internalPorts ? [...fwd.internalPorts] : [allocateAutoPort()],
    probePath: fwd.probePath || '/',
    probeExpectedStatuses:
      fwd.probeExpectedStatuses && fwd.probeExpectedStatuses.length > 0
        ? [...fwd.probeExpectedStatuses]
        : undefined,
    responseHeaderTimeoutMs: fwd.responseHeaderTimeoutMs ?? 0,
  }))
}

export function createEdgePicker(opts: EdgeRaceOptions): {
  pick: () => Promise<string>
  invalidate: (edge?: string) => void
} {
  const handshakes = opts.handshakes ?? 2
  const deadlineMs = opts.deadlineMs ?? 4500
  const cacheTtlMs = opts.cacheTtlMs ?? 20_000
  const rejectUnauthorized = opts.rejectUnauthorized ?? true
  const log = opts.log ?? (() => {})
  const edges = Array.from(new Set(opts.edges))

  let cached: { edge: string; expiresAt: number } | null = null
  let inflight: Promise<string> | null = null
  let epoch = 0

  function invalidate(edge?: string) {
    epoch++
    if (!cached) return
    if (!edge || cached.edge === edge) cached = null
  }

  function raceOnce(raceEpoch: number): Promise<string> {
    return new Promise((resolvePromise, reject) => {
      const sockets = new Set<tls.TLSSocket>()
      const errors = new Map<string, string>()
      let cancelled = false
      let settled = false
      let remaining = edges.length
      let deadline: ReturnType<typeof setTimeout> | null = null

      if (remaining === 0) {
        reject(new Error('no edges configured'))
        return
      }

      const cleanup = () => {
        cancelled = true
        if (deadline) {
          clearTimeout(deadline)
          deadline = null
        }
        for (const sock of sockets) {
          if (!sock.destroyed) sock.destroy()
        }
        sockets.clear()
      }

      const formatErrors = () => {
        if (errors.size === 0) return ''
        return Array.from(errors.entries())
          .map(([candidate, detail]) => `${candidate}: ${detail}`)
          .join('; ')
      }

      const win = (edge: string) => {
        if (settled) return
        settled = true
        cleanup()
        if (cacheTtlMs > 0 && epoch === raceEpoch) cached = { edge, expiresAt: Date.now() + cacheTtlMs }
        resolvePromise(edge)
      }

      const failAll = (reason: string) => {
        if (settled) return
        settled = true
        cleanup()
        const detail = formatErrors()
        const full = detail ? `${reason} (${detail})` : reason
        log(`edge picker: ${full}`)
        reject(new Error(full))
      }

      deadline = setTimeout(() => failAll(`edge race timed out after ${deadlineMs}ms`), deadlineMs)
      deadline.unref?.()

      const probeHandshake = (host: string) =>
        new Promise<void>((res, rej) => {
          if (cancelled) {
            rej(new Error('cancelled'))
            return
          }
          const sock = tls.connect({
            host,
            port: 443,
            servername: opts.servername,
            family: 4,
            rejectUnauthorized,
          })
          sockets.add(sock)
          let done = false
          const finish = (err?: Error) => {
            if (done) return
            done = true
            sockets.delete(sock)
            if (!sock.destroyed) sock.destroy()
            if (err) rej(err)
            else res()
          }
          sock.once('secureConnect', () => finish())
          sock.once('error', err => finish(err))
          sock.once('close', () => finish(new Error('closed before TLS handshake')))
        })

      const runCandidate = async (candidate: string) => {
        try {
          let target = candidate
          if (!/^\d+\.\d+\.\d+\.\d+$/.test(candidate)) {
            const resolved = await lookup(candidate, { family: 4 })
            if (cancelled) return
            target = resolved.address
          }
          for (let i = 0; i < handshakes; i++) {
            if (cancelled) return
            await probeHandshake(target)
          }
          if (!cancelled) win(target)
        } catch (error) {
          const err = error as NodeJS.ErrnoException
          errors.set(candidate, err.code ? `${err.code}: ${err.message}` : (err.message ?? String(error)))
          remaining--
          if (remaining === 0 && !settled) failAll('no Cloudflare edge reachable')
        }
      }

      for (const candidate of edges) {
        void runCandidate(candidate)
      }
    })
  }

  function pick(): Promise<string> {
    if (cached && Date.now() < cached.expiresAt) return Promise.resolve(cached.edge)
    if (!inflight) {
      const raceEpoch = epoch
      const race = raceOnce(raceEpoch).finally(() => {
        if (inflight === race) inflight = null
      })
      inflight = race
    }
    return inflight
  }

  return { pick, invalidate }
}

export function createHttpProxy(opts: {
  name: string
  listenPort: number
  getBackends: () => BackendState[]
  idleSocketTimeoutMs?: number
  responseHeaderTimeoutMs?: number
  log?: (msg: string) => void
}): Promise<ProxyHandle> {
  const idleSocketTimeoutMs = opts.idleSocketTimeoutMs ?? 60_000
  const responseHeaderTimeoutMs = opts.responseHeaderTimeoutMs ?? 0
  const log = opts.log ?? (() => {})

  const sendText = (res: http.ServerResponse, status: number, headers: http.OutgoingHttpHeaders, body: string) => {
    if (res.headersSent || res.destroyed || res.writableEnded) return
    try {
      res.writeHead(status, headers)
      res.end(body)
    } catch (error) {
      log(`${opts.name}: failed to send ${status} response: ${error}`)
      try {
        if (!res.destroyed) res.destroy()
      } catch {}
    }
  }

  const handleRequest = (req: http.IncomingMessage, res: http.ServerResponse) => {
    req.socket?.setNoDelay(true)
    res.setTimeout(0)

    const safeBodyless = isSafeBodylessRequest(req)
    const outHeaders = stripHopByHopHeaders(req.headers, { preserveContentLength: true })
    const expect = req.headers.expect
    if (typeof expect === 'string' && expect.toLowerCase() === '100-continue') {
      delete outHeaders.expect
    }

    const earlyHeaders = (): http.OutgoingHttpHeaders => {
      const headers: http.OutgoingHttpHeaders = { 'content-type': 'text/plain; charset=utf-8' }
      if (!req.complete) headers.connection = 'close'
      return headers
    }

    type Attempt = {
      fresh: boolean
      retried: boolean
      preferId?: string
      excludeId?: string
    }

    const dispatch = (attempt: Attempt) => {
      const backends = opts.getBackends()
      let backend: BackendState | null = null
      if (attempt.preferId) {
        backend = backends.find(b => b.id === attempt.preferId && b.ready) ?? null
      }
      if (!backend) backend = pickBackend(backends, attempt.excludeId)
      if (!backend) {
        sendText(res, 503, earlyHeaders(), `${opts.name}: no healthy tunnel backend available`)
        return
      }
      const chosen = backend

      chosen.inFlight++
      let released = false
      const release = () => {
        if (released) return
        released = true
        chosen.inFlight = Math.max(0, chosen.inFlight - 1)
      }

      let upReq: http.ClientRequest
      try {
        upReq = http.request({
          host: '127.0.0.1',
          port: chosen.port,
          method: req.method,
          path: req.url,
          headers: outHeaders,
          agent: attempt.fresh ? false : chosen.agent,
        })
      } catch (error) {
        release()
        log(`${opts.name}: rejected request (${error instanceof Error ? error.message : String(error)})`)
        sendText(
          res,
          400,
          { 'content-type': 'text/plain; charset=utf-8', connection: 'close' },
          `${opts.name}: bad request`,
        )
        return
      }

      let upRes: http.IncomingMessage | null = null
      let upSocket: net.Socket | null = null
      let clientGone = false
      let headerTimer: ReturnType<typeof setTimeout> | null = null

      const clearHeaderTimer = () => {
        if (headerTimer) {
          clearTimeout(headerTimer)
          headerTimer = null
        }
      }

      const detachRequestListeners = () => {
        res.off('finish', onResFinish)
        res.off('close', onResClose)
        req.off('aborted', onReqAborted)
        req.off('close', onReqClose)
      }

      const onResFinish = () => release()
      const onResClose = () => {
        if (!res.writableFinished) abortUpstream()
        else release()
      }
      const onReqAborted = () => abortUpstream()
      const onReqClose = () => {
        if (!req.complete) abortUpstream()
      }

      const abortUpstream = () => {
        clearHeaderTimer()
        clientGone = true
        detachRequestListeners()
        try {
          upReq.destroy()
        } catch {}
        try {
          upRes?.destroy()
        } catch {}
        release()
      }

      res.once('finish', onResFinish)
      res.once('close', onResClose)
      req.once('aborted', onReqAborted)
      req.once('close', onReqClose)

      if (responseHeaderTimeoutMs > 0) {
        headerTimer = setTimeout(() => {
          headerTimer = null
          const timeoutError = Object.assign(
            new Error(`upstream response header timeout after ${responseHeaderTimeoutMs}ms`),
            { code: 'ETIMEDOUT' },
          )
          try {
            upReq.destroy(timeoutError)
          } catch {}
        }, responseHeaderTimeoutMs)
        headerTimer.unref?.()
      }

      upReq.on('socket', (sock: net.Socket) => {
        upSocket = sock
        clearIdleTimer(sock)
        sock.setTimeout(0)
        sock.setNoDelay(true)
      })

      upReq.on('close', clearHeaderTimer)

      upReq.on('response', response => {
        clearHeaderTimer()
        upRes = response
        if (clientGone || res.destroyed || res.writableEnded) {
          response.destroy()
          detachRequestListeners()
          release()
          return
        }

        const status = response.statusCode ?? 502
        const preserveContentLength = !(status >= 100 && status < 200) && status !== 204
        const resHeaders = stripHopByHopHeaders(response.headers, { preserveContentLength })
        try {
          res.writeHead(status, response.statusMessage, resHeaders)
          res.flushHeaders()
        } catch (error) {
          log(`${opts.name}: failed to forward response headers: ${error}`)
          response.destroy()
          detachRequestListeners()
          if (!res.headersSent) {
            sendText(res, 502, earlyHeaders(), `${opts.name}: upstream response header error`)
          } else if (!res.destroyed) {
            res.destroy()
          }
          release()
          return
        }

        response.on('error', () => {
          if (!res.destroyed) res.destroy()
        })

        response.on('close', () => {
          if (!response.complete && !res.writableFinished && !res.destroyed) {
            res.destroy()
          }
          if (attempt.fresh) {
            const freshSocket = upSocket ?? upReq.socket
            if (freshSocket) {
              clearIdleTimer(freshSocket)
              if (!freshSocket.destroyed) freshSocket.destroy()
            }
          }
        })

        response.pipe(res)
      })

      upReq.on('error', (error: NodeJS.ErrnoException) => {
        clearHeaderTimer()
        if (clientGone) {
          release()
          return
        }
        if (res.headersSent) {
          try {
            upRes?.destroy()
          } catch {}
          if (!res.destroyed && !res.writableFinished) res.destroy()
          detachRequestListeners()
          release()
          return
        }
        if (res.destroyed || res.writableEnded) {
          detachRequestListeners()
          release()
          return
        }
        release()

        // RFC 9110 section 9.2.2: retry once only for bodyless safe GET/HEAD before any response.
        if (!attempt.retried && safeBodyless) {
          if (isReusedResetError(error, upReq)) {
            const current = opts.getBackends()
            const same = current.find(b => b.id === chosen.id && b.ready)
            const target = same ?? pickBackend(current)
            if (target) {
              detachRequestListeners()
              log(`${opts.name}: retrying safe ${req.method} on fresh socket after reused-socket reset (${chosen.id} -> ${target.id})`)
              dispatch({ fresh: true, retried: true, preferId: target.id })
              return
            }
          } else if (!upReq.reusedSocket && CONNECT_FAILURE_CODES.has(error.code ?? '')) {
            const ready = opts.getBackends().filter(b => b.ready)
            if (ready.length > 1) {
              const target = pickBackend(opts.getBackends(), chosen.id)
              if (target) {
                detachRequestListeners()
                log(`${opts.name}: retrying safe ${req.method} on another ready backend after connect failure (${chosen.id} -> ${target.id})`)
                dispatch({ fresh: true, retried: true, excludeId: chosen.id })
                return
              }
            }
          }
        }

        detachRequestListeners()
        const timedOut = error.code === 'ETIMEDOUT'
        const status = timedOut ? 504 : 502
        const detail = timedOut ? 'upstream response header timeout' : `upstream error (${error.code ?? error.message})`
        sendText(res, status, earlyHeaders(), `${opts.name}: ${detail}`)
      })

      if (safeBodyless) {
        upReq.end()
      } else {
        req.on('error', () => {
          abortUpstream()
          if (!res.destroyed) res.destroy()
        })
        req.pipe(upReq)
      }
    }

    dispatch({ fresh: false, retried: false })
  }

  const server = http.createServer(handleRequest)
  server.on('checkContinue', (req, res) => {
    try {
      res.writeContinue()
    } catch (error) {
      log(`${opts.name}: failed to send 100 Continue: ${error}`)
      try {
        res.destroy()
      } catch {}
      return
    }
    handleRequest(req, res)
  })

  // Disable active response inactivity timeout for long SSE streams; keep header and idle deadlines bounded.
  server.requestTimeout = 0
  server.headersTimeout = 30_000
  server.keepAliveTimeout = idleSocketTimeoutMs

  server.on('upgrade', (req, clientSocket: net.Socket, clientHead: Buffer) => {
    const hasTransferEncoding = req.headers['transfer-encoding'] !== undefined
    const rawCl = req.headers['content-length']
    const clText = Array.isArray(rawCl) ? rawCl[0] : rawCl
    const hasNonZeroLength = clText !== undefined && (!/^\d+$/.test(clText.trim()) || Number(clText.trim()) > 0)
    if (hasTransferEncoding || hasNonZeroLength) {
      clientSocket.end('HTTP/1.1 400 Bad Request\r\nConnection: close\r\nContent-Length: 0\r\n\r\n')
      return
    }

    const backend = pickBackend(opts.getBackends())
    if (!backend) {
      clientSocket.end('HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\nContent-Length: 0\r\n\r\n')
      return
    }

    backend.inFlight++
    let released = false
    const release = () => {
      if (released) return
      released = true
      backend.inFlight = Math.max(0, backend.inFlight - 1)
    }

    let tornDown = false
    let flushingError = false
    let clientEnded = false
    let upstreamEnded = false
    let gotUpstreamBytes = false
    let handshakeTimer: ReturnType<typeof setTimeout> | null = null
    let clientEndWatchdog: ReturnType<typeof setTimeout> | null = null
    let upstreamEndWatchdog: ReturnType<typeof setTimeout> | null = null

    const clearWatchdogs = () => {
      if (handshakeTimer) {
        clearTimeout(handshakeTimer)
        handshakeTimer = null
      }
      if (clientEndWatchdog) {
        clearTimeout(clientEndWatchdog)
        clientEndWatchdog = null
      }
      if (upstreamEndWatchdog) {
        clearTimeout(upstreamEndWatchdog)
        upstreamEndWatchdog = null
      }
    }

    const upstream = net.connect({ host: '127.0.0.1', port: backend.port, allowHalfOpen: true })
    upstream.setNoDelay(true)
    clientSocket.setNoDelay(true)

    const teardown = () => {
      if (tornDown) return
      tornDown = true
      clearWatchdogs()
      release()
      if (!clientSocket.destroyed) clientSocket.destroy()
      if (!upstream.destroyed) upstream.destroy()
    }

    const onFirstUpstreamData = () => {
      gotUpstreamBytes = true
      if (handshakeTimer) {
        clearTimeout(handshakeTimer)
        handshakeTimer = null
      }
      upstream.setTimeout(0)
      clientSocket.setTimeout(0)
      upstream.setKeepAlive(true, 15_000)
      clientSocket.setKeepAlive(true, 15_000)
    }

    upstream.once('data', onFirstUpstreamData)
    upstream.pause()

    handshakeTimer = setTimeout(() => {
      handshakeTimer = null
      if (gotUpstreamBytes || tornDown) return
      log(`${opts.name}: upgrade handshake timed out after 10s`)
      upstream.destroy(new Error('upgrade handshake timeout'))
      teardown()
    }, UPGRADE_HANDSHAKE_TIMEOUT_MS)
    handshakeTimer.unref?.()

    upstream.once('connect', () => {
      if (tornDown) return
      upstream.write(buildRawUpgradeRequest(req))
      if (clientHead.length > 0) upstream.write(clientHead)
      clientSocket.pipe(upstream)
      upstream.pipe(clientSocket)
      upstream.resume()
    })

    clientSocket.once('end', () => {
      clientEnded = true
      if (!upstream.writableEnded) upstream.end()
      if (upstreamEnded) {
        teardown()
        return
      }
      if (clientEndWatchdog) clearTimeout(clientEndWatchdog)
      clientEndWatchdog = setTimeout(() => {
        clientEndWatchdog = null
        if (!upstreamEnded) teardown()
      }, UPGRADE_HALF_CLOSE_WATCHDOG_MS)
      clientEndWatchdog.unref?.()
    })

    upstream.once('end', () => {
      upstreamEnded = true
      if (!clientSocket.writableEnded) clientSocket.end()
      if (clientEnded) {
        teardown()
        return
      }
      if (upstreamEndWatchdog) clearTimeout(upstreamEndWatchdog)
      upstreamEndWatchdog = setTimeout(() => {
        upstreamEndWatchdog = null
        if (!clientEnded) teardown()
      }, UPGRADE_HALF_CLOSE_WATCHDOG_MS)
      upstreamEndWatchdog.unref?.()
    })

    upstream.on('error', () => {
      if (
        !tornDown &&
        !flushingError &&
        !clientSocket.destroyed &&
        !clientSocket.writableEnded &&
        !gotUpstreamBytes &&
        upstream.bytesRead === 0
      ) {
        clearWatchdogs()
        flushingError = true
        try {
          clientSocket.end('HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n', () => teardown())
          return
        } catch {
          flushingError = false
        }
      }
      teardown()
    })
    clientSocket.on('error', teardown)
    upstream.on('close', () => {
      if (!flushingError) teardown()
    })
    clientSocket.on('close', teardown)
  })

  return new Promise((resolvePromise, reject) => {
    server.once('error', reject)
    server.listen(opts.listenPort, '127.0.0.1', () => {
      server.off('error', reject)
      server.on('error', error => {
        log(`${opts.name}: proxy server error: ${error.message}`)
      })
      const addr = server.address() as net.AddressInfo
      resolvePromise({
        server,
        port: addr.port,
        close: () =>
          new Promise<void>(res => {
            server.closeAllConnections?.()
            server.close(() => res())
          }),
      })
    })
  })
}

export function probeBackendHttp(
  port: number,
  path: string,
  agent: http.Agent,
  expectedStatuses?: number[],
  timeoutMs = 4000,
): Promise<boolean> {
  return new Promise(resolvePromise => {
    let settled = false
    let drainTimer: ReturnType<typeof setTimeout> | null = null
    let req: http.ClientRequest | null = null

    const done = (ok: boolean) => {
      if (settled) return
      settled = true
      clearTimeout(timer)
      resolvePromise(ok)
    }

    const timer = setTimeout(() => {
      try {
        req?.destroy()
      } catch {}
      done(false)
    }, timeoutMs)
    timer.unref?.()

    try {
      req = http.request(
        {
          host: '127.0.0.1',
          port,
          method: 'GET',
          path,
          agent,
          headers: { 'user-agent': 'ssh-tunnel-probe' },
        },
        res => {
          const status = res.statusCode ?? 0
          const ok =
            expectedStatuses && expectedStatuses.length > 0
              ? expectedStatuses.includes(status)
              : status >= 200 && status < 500
          const socket = res.socket ?? req?.socket ?? null
          res.resume()

          const clearDrainTimer = () => {
            if (drainTimer) {
              clearTimeout(drainTimer)
              drainTimer = null
            }
          }
          res.once('end', clearDrainTimer)
          res.once('close', clearDrainTimer)
          res.once('error', clearDrainTimer)
          drainTimer = setTimeout(() => {
            drainTimer = null
            if (socket && !socket.destroyed) socket.destroy()
          }, PROBE_BODY_DRAIN_MS)
          drainTimer.unref?.()

          done(ok)
        },
      )
    } catch {
      done(false)
      return
    }

    req.on('socket', (sock: net.Socket) => {
      clearIdleTimer(sock)
      sock.setTimeout(0)
      sock.setNoDelay(true)
    })

    req.on('error', () => done(false))
    req.end()
  })
}

export async function startSupervisor(configFile?: string) {
  const pathArg = configFile ?? process.argv[2]
  if (!pathArg) throw new Error('usage: bun ssh-tunnel.ts <config.json>')
  const resolvedConfig = resolve(pathArg)
  const dir = dirname(resolvedConfig)
  const config = JSON.parse(readFileSync(resolvedConfig, 'utf8')) as Config

  for (const field of ['host', 'accessClientId', 'accessClientSecret', 'sshUser', 'hostKeyAlias', 'identityFile'] as const) {
    if (typeof config[field] !== 'string' || config[field].trim() === '') {
      throw new Error(`config.${field} must be a non-empty string`)
    }
  }

  const services = resolveServiceSpecs(config)
  const logFile = process.env.TUNNEL_LOG_FILE || join(dir, 'ssh-tunnel.log')
  const noRaisePriority = process.env.TUNNEL_NO_RAISE_PRIORITY === '1'
  // DNS can hand out an address on a lossy route, so any extra Cloudflare addresses are raced against it.
  const edges = [...(config.edges ?? []), config.host]

  function log(message: string) {
    try {
      if ((statSync(logFile, { throwIfNoEntry: false })?.size ?? 0) > 256 * 1024) {
        renameSync(logFile, `${logFile}.1`)
      }
      appendFileSync(logFile, `${new Date().toLocaleString('sv-SE')} ${message}\n`)
    } catch {}
  }

  installCleanupHandlers(log)

  // Task Scheduler starts this below normal, where a busy CPU froze it for 10 s and ssh gave up.
  function raisePriority(pid: number) {
    if (noRaisePriority) return
    try {
      os.setPriority(pid, os.constants.priority.PRIORITY_HIGH)
    } catch (error) {
      log(`priority of ${pid} not raised: ${error}`)
    }
  }

  const edgePicker = createEdgePicker({
    edges,
    servername: config.host,
    handshakes: 2,
    cacheTtlMs: 20_000,
    rejectUnauthorized: true,
    log,
  })

  // Bun checks the certificate against the URL's host, so the address is swapped here, below TLS.
  const swap = net.createServer({ pauseOnConnect: true }, local => {
    local.setNoDelay(true)
    local.on('error', () => local.destroy())

    let buffer = Buffer.alloc(0)
    let headerDone = false
    let headerTimer: ReturnType<typeof setTimeout> | null = null
    let responded = false
    let failedBefore200 = false

    const clearHeaderTimer = () => {
      if (headerTimer) {
        clearTimeout(headerTimer)
        headerTimer = null
      }
    }

    const failBefore200 = () => {
      if (responded || failedBefore200) return
      failedBefore200 = true
      clearHeaderTimer()
      if (local.destroyed) return
      try {
        local.end('HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\nContent-Length: 0\r\n\r\n', () => local.destroy())
      } catch {
        local.destroy()
      }
    }

    const startTunnel = (edge: string, remainder: Buffer) => {
      let connected = false
      let connectedAt = 0
      const sock = net.connect({ host: edge, port: 443, family: 4 })
      sock.setNoDelay(true)
      sock.setTimeout(SWAP_CONNECT_TIMEOUT_MS, () => {
        edgePicker.invalidate(edge)
        sock.destroy(new Error('edge connect timeout'))
      })
      sock.on('error', () => {
        edgePicker.invalidate(edge)
        if (!responded) failBefore200()
        else if (!local.destroyed) local.destroy()
      })
      sock.on('close', () => {
        if (!connected || Date.now() - connectedAt < SWAP_PREMATURE_CLOSE_MS) edgePicker.invalidate(edge)
        if (responded) {
          if (!local.destroyed) local.destroy()
        } else {
          failBefore200()
        }
      })
      local.on('close', () => {
        if (!sock.destroyed) sock.destroy()
      })
      sock.once('connect', () => {
        if (local.destroyed) {
          sock.destroy()
          return
        }
        connected = true
        connectedAt = Date.now()
        sock.setTimeout(0)
        log(`relay: using ${edge}`)
        responded = true
        local.write('HTTP/1.1 200 OK\r\n\r\n')
        if (remainder.length > 0) sock.write(remainder)
        local.pipe(sock)
        sock.pipe(local)
        local.resume()
      })
    }

    const onData = (chunk: Buffer) => {
      if (headerDone) return
      buffer = Buffer.concat([buffer, chunk])
      const headerEnd = buffer.indexOf('\r\n\r\n')
      if (headerEnd === -1) {
        if (buffer.length > SWAP_HEADER_CAP) {
          headerDone = true
          clearHeaderTimer()
          local.destroy()
        }
        return
      }
      if (headerEnd + 4 > SWAP_HEADER_CAP) {
        headerDone = true
        clearHeaderTimer()
        local.destroy()
        return
      }
      headerDone = true
      clearHeaderTimer()
      local.off('data', onData)
      local.pause()
      const remainder = Buffer.from(buffer.subarray(headerEnd + 4))
      buffer = Buffer.alloc(0)
      void (async () => {
        let edge = ''
        try {
          edge = await edgePicker.pick()
        } catch {
          if (edge) edgePicker.invalidate(edge)
          log('relay: no Cloudflare address reachable (offline?)')
          failBefore200()
          return
        }
        if (local.destroyed) return
        startTunnel(edge, remainder)
      })()
    }

    local.on('data', onData)
    local.on('close', clearHeaderTimer)
    local.resume()

    headerTimer = setTimeout(() => {
      headerTimer = null
      if (headerDone) return
      headerDone = true
      local.destroy()
    }, SWAP_HEADER_TIMEOUT_MS)
    headerTimer.unref?.()
  })

  // Raw TCP-to-Cloudflare-WebSocket relay on config.relayPort.
  const relay = net.createServer({ pauseOnConnect: true }, local => {
    local.setNoDelay(true)

    let ws: WebSocket | null = null
    let tornDown = false
    let drainTimer: ReturnType<typeof setInterval> | null = null
    let drainDeadline: ReturnType<typeof setTimeout> | null = null
    let giveUp: ReturnType<typeof setTimeout> | null = null
    let waitingLocalDrain = false

    const clearDrainTimers = () => {
      if (drainTimer) {
        clearInterval(drainTimer)
        drainTimer = null
      }
      if (drainDeadline) {
        clearTimeout(drainDeadline)
        drainDeadline = null
      }
    }

    const teardown = () => {
      if (tornDown) return
      tornDown = true
      clearDrainTimers()
      if (giveUp) {
        clearTimeout(giveUp)
        giveUp = null
      }
      if (ws) {
        try {
          if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) ws.close()
        } catch {}
      }
      if (!local.destroyed) local.destroy()
    }

    local.on('error', teardown)
    local.on('close', teardown)

    const socket = new WebSocket(`wss://${config.host}/`, {
      headers: {
        'CF-Access-Client-Id': config.accessClientId,
        'CF-Access-Client-Secret': config.accessClientSecret,
      },
      proxy: `http://127.0.0.1:${(swap.address() as net.AddressInfo).port}`,
    } as unknown as string[])
    ws = socket
    const flowSocket = socket as FlowControlledWebSocket
    socket.binaryType = 'arraybuffer'

    giveUp = setTimeout(() => {
      giveUp = null
      log('relay: no answer in 10s')
      teardown()
    }, 10_000)
    giveUp.unref?.()

    socket.onopen = () => {
      if (giveUp) {
        clearTimeout(giveUp)
        giveUp = null
      }
      if (tornDown) {
        try {
          socket.close()
        } catch {}
        return
      }
      local.on('data', chunk => {
        if (tornDown) return
        if (socket.readyState !== WebSocket.OPEN) {
          teardown()
          return
        }
        socket.send(chunk)
        if (socket.bufferedAmount < 1 << 20) return
        if (drainTimer || drainDeadline) return
        local.pause()
        drainDeadline = setTimeout(() => {
          drainDeadline = null
          log('relay: websocket send buffer did not drain within 15s')
          teardown()
        }, RELAY_DRAIN_DEADLINE_MS)
        drainDeadline.unref?.()
        drainTimer = setInterval(() => {
          if (socket.readyState !== WebSocket.OPEN) {
            clearDrainTimers()
            teardown()
            return
          }
          if (socket.bufferedAmount < 1 << 18) {
            clearDrainTimers()
            if (socket.readyState === WebSocket.OPEN && !tornDown && !local.destroyed) local.resume()
          }
        }, 5)
        drainTimer.unref?.()
      })
      local.resume()
    }

    socket.onmessage = event => {
      if (tornDown) return
      const chunk = new Uint8Array(event.data as ArrayBuffer)
      const ok = local.write(chunk)
      if (local.writableLength > RELAY_LOCAL_BUFFER_CAP) {
        log('relay: local write buffer overflow')
        teardown()
        return
      }
      if (!ok && !local.destroyed && !waitingLocalDrain) {
        waitingLocalDrain = true
        if (typeof flowSocket.pause === 'function') flowSocket.pause()
        local.once('drain', () => {
          waitingLocalDrain = false
          if (!tornDown && socket.readyState === WebSocket.OPEN && !local.destroyed) {
            if (typeof flowSocket.resume === 'function') flowSocket.resume()
          }
        })
      }
    }

    socket.onerror = event => {
      log(`relay: ${(event as ErrorEvent).message ?? 'error'}`)
      teardown()
    }

    socket.onclose = event => {
      log(`relay: closed, code ${event.code}`)
      teardown()
    }
  })

  const shared = {
    authHalted: false,
    authTail: Promise.resolve(),
  }

  function acquireAuthLock(): Promise<() => void> {
    let releaseLock!: () => void
    const held = new Promise<void>(resolvePromise => {
      releaseLock = resolvePromise
    })
    const previous = shared.authTail
    shared.authTail = previous.then(() => held)
    return previous.then(() => {
      let done = false
      return () => {
        if (done) return
        done = true
        releaseLock()
      }
    })
  }

  function nextBackoff(failures: number): number {
    const base = Math.min(500 * 2 ** Math.max(0, failures), 10_000)
    return Math.round(base * (1 + Math.random() * 0.3))
  }

  const allBackends: BackendState[] = []
  const slotReprobes = new Set<() => void>()

  function reprobeBackends() {
    for (const fn of Array.from(slotReprobes)) {
      try {
        fn()
      } catch {}
    }
  }

  function destroyIdleBackendSockets() {
    for (const backend of allBackends) {
      const free = backend.agent.freeSockets as Record<string, net.Socket[] | undefined>
      for (const list of Object.values(free)) {
        if (!list) continue
        for (const sock of list) {
          if (!sock.destroyed) sock.destroy()
        }
      }
    }
  }

  let lastTick = Date.now()
  const wakeInterval = setInterval(() => {
    const now = Date.now()
    const gap = now - lastTick
    lastTick = now
    if (gap <= 10_000) return
    log(`wake detected after ${Math.round(gap / 1000)}s gap; invalidating edge cache and reprobing backends`)
    edgePicker.invalidate()
    destroyIdleBackendSockets()
    reprobeBackends()
  }, 2000)
  wakeInterval.unref?.()

  async function monitorBackend(
    service: ServiceSpec,
    state: BackendState,
    gen: number,
    pid: number,
    ssh: Bun.Subprocess,
    exitPromise: Promise<number>,
    isExited: () => boolean,
  ) {
    const genOk = () => !isExited() && state.generation === gen
    // Dedicated probe agent keeps health checks isolated when the application pool is saturated.
    const probeAgent = createBackendAgent(60_000, { maxSockets: 4, maxFreeSockets: 1 })

    let wakeResolve: (() => void) | null = null
    let wakePending = false
    const wake = () => {
      const fn = wakeResolve
      wakeResolve = null
      if (fn) fn()
      else wakePending = true
    }
    slotReprobes.add(wake)
    void exitPromise.then(wake)

    const sleep = (ms: number): Promise<void> =>
      new Promise<void>(resolvePromise => {
        if (wakePending) {
          wakePending = false
          resolvePromise()
          return
        }
        let done = false
        const finish = () => {
          if (done) return
          done = true
          clearTimeout(timer)
          if (wakeResolve === onWake) wakeResolve = null
          resolvePromise()
        }
        const onWake = () => finish()
        const timer = setTimeout(finish, ms)
        timer.unref?.()
        wakeResolve = onWake
        if (!genOk()) finish()
      })

    const ownedNow = async (): Promise<'owned' | 'lost' | 'unknown'> => {
      const owner = await findListeningPids(state.port)
      if (owner.status === 'unknown') return 'unknown'
      if (owner.status === 'occupied' && owner.pids.length === 1 && owner.pids[0] === pid) return 'owned'
      return 'lost'
    }

    const killSsh = () => {
      if (isExited()) return
      try {
        ssh.kill()
      } catch {}
    }

    try {
      while (genOk()) {
        if (!state.ready) {
          let probeAttempts = 0
          while (genOk()) {
            const ok = await probeBackendHttp(
              state.port,
              service.probePath,
              probeAgent,
              service.probeExpectedStatuses,
              4000,
            )
            if (!genOk()) return
            if (ok) {
              const ownership = await ownedNow()
              if (!genOk()) return
              if (ownership === 'lost') {
                log(`${state.id}: lost exclusive ownership of 127.0.0.1:${state.port} while probing; restarting ssh ${pid}`)
                killSsh()
                return
              }
              state.ready = true
              log(`${state.id}: ready on 127.0.0.1:${state.port} (ssh ${pid})`)
              break
            }
            probeAttempts++
            if (probeAttempts % 4 === 0) {
              const ownership = await ownedNow()
              if (!genOk()) return
              if (ownership === 'lost') {
                log(`${state.id}: lost exclusive ownership of 127.0.0.1:${state.port} while recovering; restarting ssh ${pid}`)
                killSsh()
                return
              }
            }
            await sleep(PROBE_RETRY_MS)
          }
          if (!genOk()) return
          continue
        }

        let consecutiveFailures = 0
        while (genOk()) {
          const ownership = await ownedNow()
          if (!genOk()) return
          if (ownership === 'lost') {
            state.ready = false
            log(`${state.id}: lost exclusive ownership of 127.0.0.1:${state.port}; restarting ssh ${pid}`)
            killSsh()
            return
          }
          const ok = await probeBackendHttp(
            state.port,
            service.probePath,
            probeAgent,
            service.probeExpectedStatuses,
            4000,
          )
          if (!genOk()) return
          if (ok) {
            consecutiveFailures = 0
          } else {
            consecutiveFailures++
            log(`${state.id}: health probe failed (${consecutiveFailures}/2) on 127.0.0.1:${state.port}`)
            if (consecutiveFailures >= 2) {
              state.ready = false
              consecutiveFailures = 0
              log(`${state.id}: marking backend unready after 2 failed health probes; recovering without killing ssh ${pid}`)
              break
            }
          }
          await sleep(consecutiveFailures > 0 ? HEALTH_RETRY_MS : HEALTH_INTERVAL_MS)
        }
      }
    } finally {
      slotReprobes.delete(wake)
      probeAgent.destroy()
    }
  }

  async function keepBackendSlot(service: ServiceSpec, state: BackendState, staggerMs: number) {
    if (staggerMs > 0) await Bun.sleep(staggerMs)

    let failures = 0
    let startupCheckDone = false

    while (!shared.authHalted) {
      let iterationSsh: Bun.Subprocess | null = null
      let releaseIterationAuth: (() => void) | null = null

      try {
        let occupancy = await findListeningPids(state.port)
        if (shared.authHalted) return

        if (!startupCheckDone && occupancy.status !== 'unknown') {
          startupCheckDone = true
          if (occupancy.status === 'occupied') {
            let killedOrphan = false
            for (const pid of occupancy.pids) {
              if (shared.authHalted) return
              const orphan = await isOrphanedTunnelSsh(pid, {
                relayPort: config.relayPort,
                internalPort: state.port,
                remotePort: service.remotePort,
                identityFile: config.identityFile,
                sshUser: config.sshUser,
              })
              if (shared.authHalted) return
              if (!orphan) continue
              const recheck = await findListeningPids(state.port)
              if (shared.authHalted) return
              if (recheck.status !== 'occupied' || !recheck.pids.includes(pid)) continue
              try {
                process.kill(pid, 'SIGKILL')
                log(`${state.id}: startup cleanup killed orphaned ssh pid ${pid} holding 127.0.0.1:${state.port}`)
                killedOrphan = true
              } catch (error) {
                log(`${state.id}: failed to kill orphaned ssh pid ${pid}: ${error}`)
              }
            }
            if (killedOrphan) {
              await Bun.sleep(300)
              if (shared.authHalted) return
              occupancy = await findListeningPids(state.port)
              if (shared.authHalted) return
            }
          }
        }

        if (occupancy.status === 'unknown') {
          failures++
          const wait = nextBackoff(failures)
          log(`${state.id}: port check failed (${occupancy.reason}); retry in ${(wait / 1000).toFixed(1)}s`)
          await Bun.sleep(wait)
          continue
        }
        if (occupancy.status === 'occupied') {
          failures++
          const wait = nextBackoff(failures)
          log(`${state.id}: internal port 127.0.0.1:${state.port} occupied by pid ${occupancy.pids.join(',')}; retry in ${(wait / 1000).toFixed(1)}s`)
          await Bun.sleep(wait)
          continue
        }

        // Serialize SSH spawn and authentication across all slots so a bad key cannot burst past fail2ban.
        const releaseAuth = await acquireAuthLock()
        releaseIterationAuth = releaseAuth
        if (shared.authHalted) {
          releaseIterationAuth = null
          releaseAuth()
          return
        }

        const postLockOccupancy = await findListeningPids(state.port)
        if (shared.authHalted) {
          releaseIterationAuth = null
          releaseAuth()
          return
        }
        if (postLockOccupancy.status !== 'free') {
          releaseIterationAuth = null
          releaseAuth()
          failures++
          const wait = nextBackoff(failures)
          if (postLockOccupancy.status === 'occupied') {
            log(`${state.id}: internal port 127.0.0.1:${state.port} occupied by pid ${postLockOccupancy.pids.join(',')} before spawn; retry in ${(wait / 1000).toFixed(1)}s`)
          } else {
            log(`${state.id}: port check failed before spawn (${postLockOccupancy.reason}); retry in ${(wait / 1000).toFixed(1)}s`)
          }
          await Bun.sleep(wait)
          continue
        }

        const gen = ++state.generation
        state.ready = false
        const started = Date.now()

        let ssh: Bun.Subprocess
        try {
          ssh = Bun.spawn(
            [
              join(windowsDir(), 'System32', 'OpenSSH', 'ssh.exe'),
              '-F', 'NUL',
              '-NT',
              '-p', String(config.relayPort),
              ...[
                'BatchMode=yes',
                'IdentitiesOnly=yes',
                'IdentityAgent=none',
                'StrictHostKeyChecking=yes',
                `HostKeyAlias=${config.hostKeyAlias}`,
                'HostKeyAlgorithms=ssh-ed25519',
                'Compression=no',
                'ExitOnForwardFailure=yes',
                'ConnectTimeout=12',
                'ServerAliveInterval=3',
                'ServerAliveCountMax=3',
              ].flatMap(option => ['-o', option]),
              '-i', config.identityFile,
              '-L', `127.0.0.1:${state.port}:127.0.0.1:${service.remotePort}`,
              `${config.sshUser}@127.0.0.1`,
            ],
            { stdin: 'ignore', stdout: 'ignore', stderr: 'pipe', windowsHide: true },
          )
        } catch (error) {
          releaseIterationAuth = null
          releaseAuth()
          failures++
          const wait = nextBackoff(failures)
          log(`${state.id}: failed to spawn ssh: ${error}; retry in ${(wait / 1000).toFixed(1)}s`)
          await Bun.sleep(wait)
          continue
        }

        iterationSsh = ssh
        activeChildren.add(ssh)

        let exited = false
        let authReleased = false
        const releaseAuthOnce = () => {
          if (authReleased) return
          authReleased = true
          if (releaseIterationAuth) {
            const fn = releaseIterationAuth
            releaseIterationAuth = null
            fn()
          }
        }

        const readStderr = new Response(ssh.stderr).text().catch(() => '')
        const exitPromise = ssh.exited.then(code => {
          exited = true
          activeChildren.delete(ssh)
          if (state.generation === gen) state.invalidate()
          return code
        })

        raisePriority(ssh.pid)
        log(`${state.id}: ssh ${ssh.pid} started (127.0.0.1:${state.port} -> :${service.remotePort})`)

        const bindDeadline = started + BIND_DEADLINE_MS
        let pidVerified = false
        while (!exited && state.generation === gen) {
          const remainingMs = bindDeadline - Date.now()
          if (remainingMs <= 0) break
          const owner = await findListeningPids(state.port)
          if (exited || state.generation !== gen) break
          if (owner.status === 'occupied' && owner.pids.length === 1 && owner.pids[0] === ssh.pid) {
            pidVerified = true
            break
          }
          await Promise.race([Bun.sleep(Math.min(PID_POLL_INTERVAL_MS, remainingMs)), exitPromise])
        }

        if (pidVerified) {
          releaseAuthOnce()
          void monitorBackend(service, state, gen, ssh.pid, ssh, exitPromise, () => exited).catch(error => {
            log(`${state.id}: monitor loop error: ${error}`)
          })
        } else if (!exited) {
          if (state.generation === gen) {
            log(`${state.id}: ssh ${ssh.pid} did not take exclusive ownership of 127.0.0.1:${state.port} within 18s; killing ssh`)
          } else {
            log(`${state.id}: ssh ${ssh.pid} is stale (generation changed); killing ssh`)
          }
          try {
            ssh.kill()
          } catch {}
          const terminated = await Promise.race([exitPromise.then(() => true), Bun.sleep(2000).then(() => false)])
          if (!terminated && !exited) {
            log(`${state.id}: ssh ${ssh.pid} still running 2s after kill; sending SIGKILL`)
            try {
              ssh.kill('SIGKILL')
            } catch {}
            await Promise.race([exitPromise, Bun.sleep(3000)])
          }
        }

        if (!pidVerified && !exited) {
          log(`${state.id}: ssh ${ssh.pid} did not exit after SIGKILL; abandoning slot iteration`)
          activeChildren.delete(ssh)
          if (state.generation === gen) state.invalidate()
          releaseAuthOnce()
          failures++
          const wait = nextBackoff(failures)
          await Bun.sleep(wait)
          continue
        }

        const [code, stderrText] = await Promise.all([exitPromise, readStderr])
        const reason = stderrText.trim().replace(/\s+/g, ' ').slice(-300)

        if (AUTH_ERROR_RE.test(reason)) {
          shared.authHalted = true
          releaseAuthOnce()
          log(`${state.id}: FATAL auth or host-key error; halting ALL automatic SSH retries to protect server fail2ban. Fix the SSH key or known_hosts entry and restart the tunnel. (${reason})`)
          return
        }

        releaseAuthOnce()

        if (shared.authHalted) {
          log(`${state.id}: ssh ${ssh.pid} ended code ${code} while the auth halt is active; not retrying. ${reason}`)
          return
        }

        failures = Date.now() - started > 30_000 ? 0 : failures + 1
        const wait = nextBackoff(failures)
        log(`${state.id}: ssh ${ssh.pid} ended code ${code} after ${Math.round((Date.now() - started) / 1000)}s, retry in ${(wait / 1000).toFixed(1)}s. ${reason}`)
        await Bun.sleep(wait)
      } catch (error) {
        log(`${state.id}: unexpected slot error: ${error}`)
        if (iterationSsh && activeChildren.has(iterationSsh)) {
          try {
            iterationSsh.kill()
          } catch {}
        }
        if (releaseIterationAuth) {
          const fn = releaseIterationAuth
          releaseIterationAuth = null
          fn()
        }
        failures++
        const wait = nextBackoff(failures)
        await Bun.sleep(wait)
      }
    }
  }

  // The fixed relay port doubles as the single-instance lock.
  relay.on('error', error => {
    log(`not started: ${error.message}`)
    cleanupChildren()
    process.exit(1)
  })
  raisePriority(process.pid)

  swap.listen(0, '127.0.0.1', () => {
    relay.listen(config.relayPort, '127.0.0.1', async () => {
      log(`supervisor ${process.pid} started (relay 127.0.0.1:${config.relayPort})`)
      let slotIndex = 0
      for (const service of services) {
        const backends: BackendState[] = service.internalPorts.map((internalPort, idx) => {
          const id = service.internalPorts.length > 1 ? `${service.name}#${idx + 1}` : service.name
          const state: BackendState = {
            id,
            port: internalPort,
            generation: 0,
            ready: false,
            inFlight: 0,
            agent: createBackendAgent(60_000),
            invalidate() {
              state.generation++
              state.ready = false
              state.agent.destroy()
              state.agent = createBackendAgent(60_000)
            },
          }
          return state
        })
        allBackends.push(...backends)

        try {
          await createHttpProxy({
            name: service.name,
            listenPort: service.publicPort,
            getBackends: () => backends,
            idleSocketTimeoutMs: 60_000,
            responseHeaderTimeoutMs: service.responseHeaderTimeoutMs,
            log,
          })
          log(`${service.name}: proxy listening on 127.0.0.1:${service.publicPort} (${backends.length} backend slot(s))`)
        } catch (error) {
          log(`${service.name}: proxy failed to bind 127.0.0.1:${service.publicPort}: ${error}`)
          cleanupChildren()
          process.exit(1)
        }

        for (const backend of backends) {
          void keepBackendSlot(service, backend, slotIndex * 250).catch(error => {
            log(`${backend.id}: slot loop stopped unexpectedly: ${error}`)
          })
          slotIndex++
        }
      }
    })
  })
}

if (import.meta.main) {
  startSupervisor().catch(error => {
    console.error(error)
    cleanupChildren()
    process.exit(1)
  })
}
