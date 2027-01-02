package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

const (
	sshHandshakeTimeout   = 12 * time.Second
	sshKeepAliveInterval  = 3 * time.Second
	sshKeepAliveMaxMissed = 3
	idleSocketTimeout     = 60 * time.Second
	probeTimeout          = 4 * time.Second
	probeRetryInterval    = 1500 * time.Millisecond
	healthCheckInterval   = 60 * time.Second
	healthRetryInterval   = 2 * time.Second
	wakeCheckInterval     = 2 * time.Second
	wakeGapThreshold      = 10 * time.Second
	maxBackoff            = 10 * time.Second
	healthySessionMinAge  = 30 * time.Second
)

// Run resolves the log path before loading config (so -H=windowsgui builds never
// lose startup errors to detached stderr), loads configPath, and runs the tunnel
// supervisor until ctx is cancelled.
func Run(ctx context.Context, configPath string) error {
	logPath := resolveLogPath(configPath)
	log := NewFileLogger(logPath)
	raiseProcessPriority(log)

	cfg, _, err := LoadConfig(configPath)
	if err != nil {
		log.Printf("not started: %v", err)
		return err
	}
	if err := RunWithConfig(ctx, cfg, log); err != nil {
		log.Printf("stopped with error: %v", err)
		return err
	}
	return nil
}

func resolveLogPath(configPath string) string {
	if env := strings.TrimSpace(os.Getenv("TUNNEL_LOG_FILE")); env != "" {
		return env
	}
	if abs, err := filepath.Abs(configPath); err == nil {
		dir := filepath.Dir(abs)
		if info, statErr := os.Stat(dir); statErr == nil && info.IsDir() {
			return filepath.Join(dir, "ssh-tunnel.log")
		}
	}
	return filepath.Join(os.TempDir(), "ssh-tunnel.log")
}

// RunWithConfig runs the supervisor with an already-loaded Config.
func RunWithConfig(ctx context.Context, cfg Config, log *FileLogger) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	specs, err := cfg.ServiceSpecs()
	if err != nil {
		return err
	}
	hostKeyAddr, err := NormalizeHostKeyAddr(cfg.HostKeyAlias)
	if err != nil {
		return err
	}

	keyBytes, err := os.ReadFile(cfg.IdentityFile)
	if err != nil {
		return fmt.Errorf("read identityFile %s: %w", cfg.IdentityFile, err)
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		return fmt.Errorf("parse identityFile %s (passphrase-free key required): %w", cfg.IdentityFile, err)
	}

	knownHostsPath, err := cfg.ResolvedKnownHostsPath()
	if err != nil {
		return err
	}
	rawHostKeyCallback, err := knownhosts.New(knownHostsPath)
	if err != nil {
		return fmt.Errorf("load known_hosts %s: %w", knownHostsPath, err)
	}
	hostKeyCallback := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if err := rawHostKeyCallback(hostname, remote, key); err != nil {
			return &fatalHostKeyError{err: err}
		}
		return nil
	}

	edges := make([]string, 0, len(cfg.Edges)+1)
	edges = append(edges, cfg.Edges...)
	edges = append(edges, cfg.Host)

	picker := NewEdgePicker(EdgePickerOptions{
		Edges:      edges,
		ServerName: cfg.Host,
		Handshakes: defaultEdgeHandshakes,
		Deadline:   defaultEdgeDeadline,
		CacheTTL:   defaultEdgeCacheTTL,
		Log:        log,
	})

	wsDialer := &WSDialer{
		Picker:       picker,
		Host:         cfg.Host,
		ClientID:     cfg.AccessClientID,
		ClientSecret: cfg.AccessClientSecret,
		Log:          log,
	}

	runCtx, cancel := context.WithCancel(ctx)
	var (
		allLanes []*sshLane
		proxies  []*ProxyHandle
		relay    *RelayHandle
		wg       sync.WaitGroup
	)
	defer func() {
		cancel()
		for _, lane := range allLanes {
			lane.closeCurrent()
		}
		wg.Wait()
		for _, p := range proxies {
			p.Wait()
		}
		if relay != nil {
			relay.Wait()
		}
	}()

	// Bind relayPort first; it doubles as the single-instance lock.
	relay, err = StartRelay(runCtx, cfg.RelayPort, wsDialer.Dial, log)
	if err != nil {
		log.Printf("not started: %v", err)
		return err
	}
	log.Printf("supervisor %d started (relay 127.0.0.1:%d)", os.Getpid(), cfg.RelayPort)

	authGate := newSSHAuthGate()

	for _, spec := range specs {
		lanes := make([]*sshLane, spec.PoolSize)
		proxyLanes := make([]ProxyLane, spec.PoolSize)
		for i := 0; i < spec.PoolSize; i++ {
			id := spec.Name
			if spec.PoolSize > 1 {
				id = fmt.Sprintf("%s#%d", spec.Name, i+1)
			}
			lane := newSSHLane(id, spec, cfg, hostKeyAddr, signer, hostKeyCallback, wsDialer.Dial, authGate, log)
			lanes[i] = lane
			proxyLanes[i] = lane
			allLanes = append(allLanes, lane)
		}

		proxyOpts := ProxyOptions{
			FileBridge:   spec.FileBridge,
			BlockedPaths: []string{cfg.ConfigPath, cfg.IdentityFile, knownHostsPath},
		}
		proxyHandle, err := StartHTTPProxyWithOptions(runCtx, spec.Name, spec.LocalPort, func() []ProxyLane {
			return proxyLanes
		}, proxyOpts, log)
		if err != nil {
			log.Printf("%s: %v", spec.Name, err)
			return err
		}
		proxies = append(proxies, proxyHandle)
		if spec.FileBridge != nil && spec.FileBridge.Enabled {
			log.Printf("%s: proxy listening on 127.0.0.1:%d (%d SSH lane(s), fileBridge enabled)", spec.Name, spec.LocalPort, spec.PoolSize)
		} else {
			log.Printf("%s: proxy listening on 127.0.0.1:%d (%d SSH lane(s))", spec.Name, spec.LocalPort, spec.PoolSize)
		}

		for _, lane := range lanes {
			l := lane
			wg.Add(1)
			go func() {
				defer wg.Done()
				l.runLoop(runCtx)
			}()
		}
	}

	// Sleep/wake wall-clock jump detector clears stale idle sockets and reprobes lanes.
	wg.Add(1)
	go func() {
		defer wg.Done()
		runWakeDetector(runCtx, picker, allLanes, log)
	}()

	<-runCtx.Done()
	return nil
}

func runWakeDetector(ctx context.Context, picker *EdgePicker, lanes []*sshLane, log *FileLogger) {
	ticker := time.NewTicker(wakeCheckInterval)
	defer ticker.Stop()
	lastWall := time.Now().Round(0) // strip monotonic clock so sleep jumps are visible
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			nowWall := time.Now().Round(0)
			gap := nowWall.Sub(lastWall)
			lastWall = nowWall
			if gap <= wakeGapThreshold {
				continue
			}
			log.Printf("wake detected after %ds gap; invalidating edge cache and reprobing lanes", int(gap.Seconds()))
			picker.Invalidate("")
			for _, lane := range lanes {
				lane.onWake()
			}
		}
	}
}

type fatalHostKeyError struct {
	err error
}

func (e *fatalHostKeyError) Error() string { return e.err.Error() }
func (e *fatalHostKeyError) Unwrap() error { return e.err }

type sshAuthGate struct {
	sem    chan struct{}
	halted atomic.Bool
}

func newSSHAuthGate() *sshAuthGate {
	return &sshAuthGate{sem: make(chan struct{}, 1)}
}

func (g *sshAuthGate) Acquire(ctx context.Context) error {
	select {
	case g.sem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *sshAuthGate) Release() {
	<-g.sem
}

func (g *sshAuthGate) IsHalted() bool {
	return g.halted.Load()
}

func (g *sshAuthGate) Halt() {
	g.halted.Store(true)
}

type laneSession struct {
	gen     uint64
	client  *ssh.Client
	appTr   *http.Transport
	probeTr *http.Transport
	freshTr *http.Transport
}

type sshLane struct {
	id              string
	spec            ServiceSpec
	cfg             Config
	hostKeyAddr     string
	signer          ssh.Signer
	hostKeyCallback ssh.HostKeyCallback
	dialTransport   func(context.Context) (net.Conn, error)
	authGate        *sshAuthGate
	log             *FileLogger

	inFlight atomic.Int64
	ready    atomic.Bool

	mu      sync.Mutex
	closed  bool
	gen     uint64
	session *laneSession
	wakeCh  chan struct{}
}

func newSSHLane(
	id string,
	spec ServiceSpec,
	cfg Config,
	hostKeyAddr string,
	signer ssh.Signer,
	hostKeyCallback ssh.HostKeyCallback,
	dialTransport func(context.Context) (net.Conn, error),
	authGate *sshAuthGate,
	log *FileLogger,
) *sshLane {
	return &sshLane{
		id:              id,
		spec:            spec,
		cfg:             cfg,
		hostKeyAddr:     hostKeyAddr,
		signer:          signer,
		hostKeyCallback: hostKeyCallback,
		dialTransport:   dialTransport,
		authGate:        authGate,
		log:             log,
		wakeCh:          make(chan struct{}, 1),
	}
}

func (l *sshLane) ID() string      { return l.id }
func (l *sshLane) IsReady() bool   { return l.ready.Load() }
func (l *sshLane) InFlight() int64 { return l.inFlight.Load() }
func (l *sshLane) IncInFlight()    { l.inFlight.Add(1) }
func (l *sshLane) DecInFlight()    { l.inFlight.Add(-1) }

func (l *sshLane) RoundTrip(req *http.Request, fresh bool) (*http.Response, error) {
	l.mu.Lock()
	sess := l.session
	l.mu.Unlock()
	if sess == nil {
		return nil, errNoReadyLane
	}
	if fresh {
		return sess.freshTr.RoundTrip(req)
	}
	return sess.appTr.RoundTrip(req)
}

func (l *sshLane) setReadyForGen(gen uint64, ready bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.session == nil || l.gen != gen {
		return false
	}
	l.ready.Store(ready)
	return true
}

func (l *sshLane) onWake() {
	l.mu.Lock()
	sess := l.session
	l.mu.Unlock()
	if sess != nil {
		sess.appTr.CloseIdleConnections()
		sess.probeTr.CloseIdleConnections()
	}
	select {
	case l.wakeCh <- struct{}{}:
	default:
	}
}

func (l *sshLane) closeCurrent() {
	l.mu.Lock()
	l.closed = true
	l.ready.Store(false)
	sess := l.session
	l.session = nil
	l.gen++
	l.mu.Unlock()
	if sess != nil {
		sess.appTr.CloseIdleConnections()
		sess.probeTr.CloseIdleConnections()
		sess.freshTr.CloseIdleConnections()
		_ = sess.client.Close()
	}
}

func (l *sshLane) runLoop(ctx context.Context) {
	failures := 0
	for {
		if ctx.Err() != nil || l.authGate.IsHalted() {
			return
		}

		client, lastRead, started, fatalAuth, err := l.connectSerialized(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if fatalAuth {
				l.log.Printf("%s: FATAL auth or host-key error; halting ALL automatic SSH retries to protect server fail2ban. Fix the SSH key or known_hosts entry and restart the tunnel. (%v)", l.id, err)
				return
			}
			if l.authGate.IsHalted() {
				return
			}
			failures++
			wait := jitteredBackoff(failures)
			l.log.Printf("%s: ssh connect failed (%v); retry in %.1fs", l.id, err, wait.Seconds())
			if !sleepContext(ctx, wait) {
				return
			}
			continue
		}

		remoteAddr := fmt.Sprintf("127.0.0.1:%d", l.spec.RemotePort)
		dialRemote := func(dialCtx context.Context, _, _ string) (net.Conn, error) {
			return client.DialContext(dialCtx, "tcp", remoteAddr)
		}

		appTr := &http.Transport{
			DialContext:           dialRemote,
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   32,
			MaxConnsPerHost:       64,
			IdleConnTimeout:       idleSocketTimeout,
			ResponseHeaderTimeout: l.spec.ResponseHeaderTimeout,
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
		}
		// Dedicated probe pool stays isolated when the 64-socket app pool is busy.
		probeTr := &http.Transport{
			DialContext:         dialRemote,
			MaxIdleConns:        1,
			MaxIdleConnsPerHost: 1,
			MaxConnsPerHost:     4,
			IdleConnTimeout:     idleSocketTimeout,
			DisableCompression:  true,
			ForceAttemptHTTP2:   false,
		}
		// Bounded non-pooled transport for safe GET/HEAD fresh-socket retries and keyed mutations.
		freshTr := &http.Transport{
			DialContext:           dialRemote,
			DisableKeepAlives:     true,
			MaxConnsPerHost:       16,
			ResponseHeaderTimeout: l.spec.ResponseHeaderTimeout,
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
		}

		l.mu.Lock()
		if l.closed || ctx.Err() != nil {
			l.mu.Unlock()
			_ = client.Close()
			return
		}
		l.gen++
		gen := l.gen
		sess := &laneSession{
			gen:     gen,
			client:  client,
			appTr:   appTr,
			probeTr: probeTr,
			freshTr: freshTr,
		}
		l.session = sess
		l.mu.Unlock()

		l.log.Printf("%s: ssh connected (-> %s)", l.id, remoteAddr)

		sessCtx, cancelSess := context.WithCancel(ctx)
		stopCtxClose := context.AfterFunc(ctx, func() { _ = client.Close() })
		var sessWG sync.WaitGroup
		sessWG.Add(2)
		go func() {
			defer sessWG.Done()
			l.runKeepAlive(sessCtx, client, lastRead)
		}()
		go func() {
			defer sessWG.Done()
			l.runHealthLoop(sessCtx, sess)
		}()

		waitErr := client.Wait()
		stopCtxClose()
		cancelSess()
		l.invalidateSession(gen, sess)
		sessWG.Wait()

		if ctx.Err() != nil || l.authGate.IsHalted() {
			return
		}

		if time.Since(started) > healthySessionMinAge {
			failures = 0
		} else {
			failures++
		}
		wait := jitteredBackoff(failures)
		l.log.Printf("%s: ssh ended after %ds (%v); retry in %.1fs", l.id, int(time.Since(started).Seconds()), waitErr, wait.Seconds())
		if !sleepContext(ctx, wait) {
			return
		}
	}
}

func (l *sshLane) invalidateSession(gen uint64, sess *laneSession) {
	l.mu.Lock()
	if l.gen == gen {
		l.ready.Store(false)
		l.session = nil
		l.gen++
	}
	l.mu.Unlock()
	sess.appTr.CloseIdleConnections()
	sess.probeTr.CloseIdleConnections()
	sess.freshTr.CloseIdleConnections()
	_ = sess.client.Close()
}

// activityConn wraps a net.Conn and records the timestamp of every successful
// Read so SSH keepalive liveness does not falsely kill an active bulk transfer.
type activityConn struct {
	net.Conn
	lastRead *atomic.Int64
}

func (c *activityConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.lastRead != nil {
		c.lastRead.Store(time.Now().UnixNano())
	}
	return n, err
}

// connectSerialized dials the WebSocket transport concurrently and acquires the
// auth semaphore only around the SSH handshake and error classification so a
// broken key or host key cannot burst past fail2ban without serializing TLS/WS.
func (l *sshLane) connectSerialized(ctx context.Context) (*ssh.Client, *atomic.Int64, time.Time, bool, error) {
	if l.authGate.IsHalted() {
		return nil, nil, time.Time{}, false, errors.New("auth halted")
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, time.Time{}, false, err
	}

	started := time.Now()
	wsConn, err := l.dialTransport(ctx)
	if err != nil {
		return nil, nil, started, false, err
	}

	if err := l.authGate.Acquire(ctx); err != nil {
		_ = wsConn.Close()
		return nil, nil, started, false, err
	}
	defer l.authGate.Release()

	if l.authGate.IsHalted() {
		_ = wsConn.Close()
		return nil, nil, started, false, errors.New("auth halted")
	}
	if err := ctx.Err(); err != nil {
		_ = wsConn.Close()
		return nil, nil, started, false, err
	}

	lastRead := &atomic.Int64{}
	lastRead.Store(time.Now().UnixNano())
	trackedConn := &activityConn{Conn: wsConn, lastRead: lastRead}

	sshCfg := &ssh.ClientConfig{
		User:              l.cfg.SSHUser,
		Auth:              []ssh.AuthMethod{ssh.PublicKeys(l.signer)},
		HostKeyCallback:   l.hostKeyCallback,
		HostKeyAlgorithms: []string{ssh.KeyAlgoED25519},
		Timeout:           sshHandshakeTimeout,
	}

	type sshResult struct {
		conn  ssh.Conn
		chans <-chan ssh.NewChannel
		reqs  <-chan *ssh.Request
		err   error
	}
	resCh := make(chan sshResult, 1)
	go func() {
		_ = trackedConn.SetDeadline(time.Now().Add(sshHandshakeTimeout))
		c, ch, r, err := ssh.NewClientConn(trackedConn, l.hostKeyAddr, sshCfg)
		if err == nil {
			_ = trackedConn.SetDeadline(time.Time{})
		}
		resCh <- sshResult{conn: c, chans: ch, reqs: r, err: err}
	}()

	hsTimer := time.NewTimer(sshHandshakeTimeout)
	defer hsTimer.Stop()

	var res sshResult
	select {
	case res = <-resCh:
	case <-hsTimer.C:
		_ = wsConn.Close()
		if late := <-resCh; late.err == nil && late.conn != nil {
			_ = late.conn.Close()
		}
		return nil, nil, started, false, fmt.Errorf("ssh handshake timed out after %s", sshHandshakeTimeout)
	case <-ctx.Done():
		_ = wsConn.Close()
		if late := <-resCh; late.err == nil && late.conn != nil {
			_ = late.conn.Close()
		}
		return nil, nil, started, false, ctx.Err()
	}

	if res.err != nil {
		_ = wsConn.Close()
		if isFatalAuthError(res.err) {
			l.authGate.Halt()
			return nil, nil, started, true, res.err
		}
		return nil, nil, started, false, res.err
	}
	if err := ctx.Err(); err != nil {
		_ = res.conn.Close()
		return nil, nil, started, false, err
	}

	return ssh.NewClient(res.conn, res.chans, res.reqs), lastRead, started, false, nil
}

func isFatalAuthError(err error) bool {
	if err == nil {
		return false
	}
	var hkErr *fatalHostKeyError
	if errors.As(err, &hkErr) {
		return true
	}
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) {
		return true
	}
	var algErr *ssh.AlgorithmNegotiationError
	if errors.As(err, &algErr) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "unable to authenticate") ||
		strings.Contains(msg, "Too many authentication failures") ||
		strings.Contains(msg, "Max auth tries exceeded") ||
		strings.Contains(msg, "no common algorithm for host key") ||
		strings.Contains(msg, "host key mismatch") ||
		strings.Contains(msg, "knownhosts:")
}

func (l *sshLane) runKeepAlive(ctx context.Context, client *ssh.Client, lastRead *atomic.Int64) {
	ticker := time.NewTicker(sshKeepAliveInterval)
	defer ticker.Stop()

	const keepAliveTimeout = sshKeepAliveInterval * sshKeepAliveMaxMissed
	recentlyActive := func(window time.Duration) bool {
		if lastRead == nil {
			return false
		}
		last := lastRead.Load()
		return last > 0 && time.Since(time.Unix(0, last)) < window
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if recentlyActive(sshKeepAliveInterval) {
				continue
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
				done <- err
			}()

			for {
				timer := time.NewTimer(keepAliveTimeout)
				select {
				case err := <-done:
					timer.Stop()
					if err != nil {
						if ctx.Err() == nil {
							l.log.Printf("%s: keepalive failed (%v); closing ssh", l.id, err)
							_ = client.Close()
						}
						return
					}
					goto nextTick
				case <-timer.C:
					if recentlyActive(keepAliveTimeout) {
						// Active inbound bytes prove the SSH transport is alive even
						// while a large transfer saturates the channel window.
						continue
					}
					l.log.Printf("%s: keepalive timed out after %s with no inbound bytes; closing ssh", l.id, keepAliveTimeout)
					_ = client.Close()
					<-done
					return
				case <-ctx.Done():
					timer.Stop()
					return
				}
			}
		nextTick:
		}
	}
}

func (l *sshLane) runHealthLoop(ctx context.Context, sess *laneSession) {
	consecutiveFailures := 0
	for {
		if ctx.Err() != nil {
			return
		}
		ok := ProbeHTTP(ctx, sess.probeTr, l.spec.ProbePath, l.spec.ProbeExpectedStatuses, probeTimeout)
		if ctx.Err() != nil {
			return
		}

		if !l.ready.Load() {
			if ok {
				consecutiveFailures = 0
				if !l.setReadyForGen(sess.gen, true) {
					return
				}
				l.log.Printf("%s: ready (-> 127.0.0.1:%d)", l.id, l.spec.RemotePort)
				if !l.waitOrWake(ctx, healthCheckInterval) {
					return
				}
				continue
			}
			if !l.waitOrWake(ctx, probeRetryInterval) {
				return
			}
			continue
		}

		if ok {
			consecutiveFailures = 0
			if !l.waitOrWake(ctx, healthCheckInterval) {
				return
			}
			continue
		}

		consecutiveFailures++
		l.log.Printf("%s: health probe failed (%d/2)", l.id, consecutiveFailures)
		if consecutiveFailures >= 2 {
			if !l.setReadyForGen(sess.gen, false) {
				return
			}
			consecutiveFailures = 0
			l.log.Printf("%s: marked unready after 2 failed health probes; recovering without closing ssh", l.id)
			if !l.waitOrWake(ctx, probeRetryInterval) {
				return
			}
			continue
		}
		if !l.waitOrWake(ctx, healthRetryInterval) {
			return
		}
	}
}

func (l *sshLane) waitOrWake(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-l.wakeCh:
		return true
	case <-timer.C:
		return true
	}
}

// ProbeHTTP performs a bounded GET request and returns true if the response status
// matches expectedStatuses (or any non-5xx 200-499 status when expectedStatuses is empty).
func ProbeHTTP(ctx context.Context, tr *http.Transport, path string, expectedStatuses []int, timeout time.Duration) bool {
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, "http://127.0.0.1"+path, nil)
	if err != nil {
		return false
	}
	req.Header.Set("User-Agent", "ssh-tunnel-probe")

	resp, err := tr.RoundTrip(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	// Drain small response bodies so the probe connection can be reused cleanly.
	_, _ = io.CopyN(io.Discard, resp.Body, 64*1024)

	if len(expectedStatuses) > 0 {
		for _, want := range expectedStatuses {
			if resp.StatusCode == want {
				return true
			}
		}
		return false
	}
	return resp.StatusCode >= 200 && resp.StatusCode < 500
}

func jitteredBackoff(failures int) time.Duration {
	shift := failures
	if shift < 0 {
		shift = 0
	}
	if shift > 6 {
		shift = 6
	}
	base := 500 * time.Millisecond << shift
	if base > maxBackoff {
		base = maxBackoff
	}
	jitter := time.Duration(float64(base) * rand.Float64() * 0.3)
	return base + jitter
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
