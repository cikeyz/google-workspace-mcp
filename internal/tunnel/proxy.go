package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http/httpguts"
)

// ProxyLane is the interface a Lane exposes to the local HTTP/1.1 proxy.
type ProxyLane interface {
	ID() string
	IsReady() bool
	InFlight() int64
	IncInFlight()
	DecInFlight()
	RoundTrip(req *http.Request, fresh bool) (*http.Response, error)
}

// ProxyHandle owns a local HTTP/1.1 proxy server and its shutdown lifecycle.
type ProxyHandle struct {
	Server   *http.Server
	Listener net.Listener
	done     chan struct{}
}

// Wait blocks until the proxy server and its shutdown routine have fully exited.
func (h *ProxyHandle) Wait() {
	if h != nil {
		<-h.done
	}
}

// ProxyOptions holds optional middleware settings for StartHTTPProxyWithOptions.
type ProxyOptions struct {
	FileBridge   *FileBridgeConfig
	BlockedPaths []string
}

// StartHTTPProxy starts a local HTTP/1.1 keep-alive reverse proxy on 127.0.0.1:<port>
// forwarding across ready lanes. It flushes SSE immediately, supports 101 WebSocket
// upgrades natively (including TCP half-close), and never automatically retries
// non-idempotent requests.
func StartHTTPProxy(
	ctx context.Context,
	name string,
	listenPort int,
	getLanes func() []ProxyLane,
	log *FileLogger,
) (*ProxyHandle, error) {
	return StartHTTPProxyWithOptions(ctx, name, listenPort, getLanes, ProxyOptions{}, log)
}

// StartHTTPProxyWithOptions starts the local HTTP/1.1 keep-alive reverse proxy
// with optional per-service middleware such as the Workspace file bridge.
func StartHTTPProxyWithOptions(
	ctx context.Context,
	name string,
	listenPort int,
	getLanes func() []ProxyLane,
	opts ProxyOptions,
	log *FileLogger,
) (*ProxyHandle, error) {
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", listenPort))
	if err != nil {
		return nil, fmt.Errorf("%s proxy listen 127.0.0.1:%d: %w", name, listenPort, err)
	}

	rt := &poolRoundTripper{
		name:     name,
		getLanes: getLanes,
		log:      log,
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = "http"
			pr.Out.URL.Host = "127.0.0.1"
			pr.Out.Host = pr.In.Host
		},
		Transport:     rt,
		FlushInterval: -1, // Flush immediately for SSE and streaming responses.
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) && ctx.Err() == nil {
				return
			}
			status := http.StatusBadGateway
			msg := fmt.Sprintf("%s: upstream error (%v)", name, err)
			if errors.Is(err, errNoReadyLane) || ctx.Err() != nil {
				status = http.StatusServiceUnavailable
				msg = fmt.Sprintf("%s: no healthy tunnel lane available", name)
			} else if isTimeoutErr(err) {
				status = http.StatusGatewayTimeout
				msg = fmt.Sprintf("%s: upstream response header timeout", name)
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
				w.Header().Set("Connection", "close")
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, msg)
		},
	}

	var handler http.Handler = proxy
	if opts.FileBridge != nil && opts.FileBridge.Enabled {
		handler = newFileBridgeHandler(name, proxy, rt, *opts.FileBridge, opts.BlockedPaths, log)
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		// ReadTimeout and WriteTimeout stay 0 so long SSE / reasoning streams are unbounded.
	}

	handle := &ProxyHandle{
		Server:   srv,
		Listener: ln,
		done:     make(chan struct{}),
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
		}
	}()

	go func() {
		defer wg.Done()
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("%s: proxy serve error: %v", name, err)
		}
	}()

	go func() {
		wg.Wait()
		close(handle.done)
	}()

	return handle, nil
}

var errNoReadyLane = errors.New("no healthy tunnel lane available")

type poolRoundTripper struct {
	name     string
	getLanes func() []ProxyLane
	log      *FileLogger
	rr       atomic.Uint64
}

func (p *poolRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	lanes := p.getLanes()
	chosen := p.pickLane(lanes, "")
	if chosen == nil {
		return nil, errNoReadyLane
	}

	safeBodyless := isSafeBodylessHTTP(req)
	// Go's http.Transport auto-retries bodyless requests with Idempotency-Key /
	// X-Idempotency-Key and GET/HEAD Upgrade requests on reused connections.
	// Routing keyed mutations and Upgrade requests through a fresh non-pooled
	// connection preserves headers while strictly preventing unintended replays.
	forceFresh := !safeBodyless && (hasIdempotencyKeyHeader(req) || len(req.Header.Values("Upgrade")) > 0)

	resp, err := p.dispatchOnce(chosen, req, forceFresh)
	if err == nil {
		return resp, nil
	}

	// If the chosen lane dropped its session before sending any bytes
	// (errNoReadyLane), retry once on a healthy sibling lane for any HTTP method.
	// Otherwise, RFC 9110 section 9.2.2: retry once ONLY for bodyless safe
	// GET/HEAD before any response when the client context is still alive.
	if req.Context().Err() != nil || (!safeBodyless && !errors.Is(err, errNoReadyLane)) {
		return nil, err
	}

	current := p.getLanes()
	retryLane := p.pickLane(current, chosen.ID())
	if retryLane == nil {
		retryLane = p.pickLane(current, "")
	}
	if retryLane == nil {
		return nil, err
	}
	p.log.Printf("%s: retrying safe %s on fresh connection (%s -> %s) after %v", p.name, req.Method, chosen.ID(), retryLane.ID(), err)
	return p.dispatchOnce(retryLane, req, true)
}

func (p *poolRoundTripper) dispatchOnce(lane ProxyLane, req *http.Request, fresh bool) (*http.Response, error) {
	lane.IncInFlight()
	resp, err := lane.RoundTrip(req, fresh)
	if err != nil {
		lane.DecInFlight()
		return nil, err
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		if err := validateUpgradeResponse(req, resp); err != nil {
			if resp.Body != nil {
				_ = resp.Body.Close()
			}
			lane.DecInFlight()
			return nil, err
		}
	}
	if resp.Body == nil {
		lane.DecInFlight()
		return resp, nil
	}
	resp.Body = wrapUpgradedBody(resp.Body, lane.DecInFlight)
	return resp, nil
}

// validateUpgradeResponse rejects invalid or mismatched 101 Switching Protocols
// responses BEFORE Go's httputil.ReverseProxy.handleUpgradeResponse can return
// without closing resp.Body (which would leak inFlight and the backend channel).
func validateUpgradeResponse(req *http.Request, resp *http.Response) error {
	reqUp := upgradeToken(req.Header)
	resUp := upgradeToken(resp.Header)
	if !isPrintableASCII(reqUp) || !isPrintableASCII(resUp) || !asciiEqualFold(reqUp, resUp) {
		return fmt.Errorf("backend tried to switch protocol %q when %q was requested", resUp, reqUp)
	}
	if _, ok := resp.Body.(io.ReadWriteCloser); !ok {
		return errors.New("internal error: 101 switching protocols response with non-writable body")
	}
	return nil
}

func isPrintableASCII(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}

func upgradeToken(h http.Header) string {
	if !httpguts.HeaderValuesContainsToken(h["Connection"], "Upgrade") {
		return ""
	}
	return h.Get("Upgrade")
}

func (p *poolRoundTripper) pickLane(lanes []ProxyLane, excludeID string) ProxyLane {
	ready := make([]ProxyLane, 0, len(lanes))
	for _, lane := range lanes {
		if lane.IsReady() {
			ready = append(ready, lane)
		}
	}
	if len(ready) == 0 {
		return nil
	}
	pool := ready
	if excludeID != "" && len(ready) > 1 {
		filtered := make([]ProxyLane, 0, len(ready)-1)
		for _, lane := range ready {
			if lane.ID() != excludeID {
				filtered = append(filtered, lane)
			}
		}
		if len(filtered) > 0 {
			pool = filtered
		}
	}

	start := int(p.rr.Add(1)-1) % len(pool)
	best := pool[start]
	bestLoad := best.InFlight()
	for i := 1; i < len(pool); i++ {
		cand := pool[(start+i)%len(pool)]
		if load := cand.InFlight(); load < bestLoad {
			best = cand
			bestLoad = load
		}
	}
	return best
}

func isSafeBodylessHTTP(req *http.Request) bool {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		return false
	}
	if len(req.TransferEncoding) > 0 {
		return false
	}
	if req.ContentLength > 0 || req.ContentLength == -1 {
		return false
	}
	if len(req.Header.Values("Upgrade")) > 0 {
		return false
	}
	return true
}

func hasIdempotencyKeyHeader(req *http.Request) bool {
	return len(req.Header.Values("Idempotency-Key")) > 0 || len(req.Header.Values("X-Idempotency-Key")) > 0
}

func isTimeoutErr(err error) bool {
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

type trackingBody struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (b *trackingBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.onClose)
	return err
}

type closeWriter interface {
	CloseWrite() error
}

// wrapUpgradedBody preserves io.ReadWriteCloser and optional CloseWrite() when
// http.Response.Body is a 101 Switching Protocols upgraded stream so Go's
// httputil.ReverseProxy keeps bidirectional I/O and TCP half-close intact.
func wrapUpgradedBody(body io.ReadCloser, onClose func()) io.ReadCloser {
	if rwc, ok := body.(io.ReadWriteCloser); ok {
		if cw, hasCW := body.(closeWriter); hasCW {
			return &trackingRWCCloseWrite{
				ReadWriteCloser: rwc,
				cw:              cw,
				onClose:         onClose,
			}
		}
		return &trackingReadWriteCloser{
			ReadWriteCloser: rwc,
			onClose:         onClose,
		}
	}
	return &trackingBody{ReadCloser: body, onClose: onClose}
}

type trackingReadWriteCloser struct {
	io.ReadWriteCloser
	once    sync.Once
	onClose func()
}

func (b *trackingReadWriteCloser) Close() error {
	err := b.ReadWriteCloser.Close()
	b.once.Do(b.onClose)
	return err
}

type trackingRWCCloseWrite struct {
	io.ReadWriteCloser
	cw      closeWriter
	once    sync.Once
	onClose func()
}

func (b *trackingRWCCloseWrite) CloseWrite() error {
	return b.cw.CloseWrite()
}

func (b *trackingRWCCloseWrite) Close() error {
	err := b.ReadWriteCloser.Close()
	b.once.Do(b.onClose)
	return err
}
