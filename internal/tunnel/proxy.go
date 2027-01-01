package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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

// StartHTTPProxy starts a local HTTP/1.1 keep-alive reverse proxy on 127.0.0.1:<port>
// forwarding across ready lanes. It flushes SSE immediately, supports 101 WebSocket
// upgrades natively, and never automatically retries non-idempotent requests.
func StartHTTPProxy(
	ctx context.Context,
	name string,
	listenPort int,
	getLanes func() []ProxyLane,
	log *FileLogger,
) (*http.Server, net.Listener, error) {
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", listenPort))
	if err != nil {
		return nil, nil, fmt.Errorf("%s proxy listen 127.0.0.1:%d: %w", name, listenPort, err)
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
			if errors.Is(err, context.Canceled) {
				return
			}
			status := http.StatusBadGateway
			msg := fmt.Sprintf("%s: upstream error (%v)", name, err)
			if errors.Is(err, errNoReadyLane) {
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

	srv := &http.Server{
		Handler:           proxy,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       60 * time.Second,
		// ReadTimeout and WriteTimeout stay 0 so long SSE / reasoning streams are unbounded.
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("%s: proxy serve error: %v", name, err)
		}
	}()

	return srv, ln, nil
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
	resp, err := p.dispatchOnce(chosen, req, false)
	if err == nil {
		return resp, nil
	}

	// RFC 9110 section 9.2.2: retry once ONLY for bodyless safe GET/HEAD before any
	// response when the client context is still alive. Never replay POST or bodies.
	if !safeBodyless || req.Context().Err() != nil {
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
	if resp.Body == nil {
		lane.DecInFlight()
		return resp, nil
	}
	resp.Body = wrapUpgradedBody(resp.Body, lane.DecInFlight)
	return resp, nil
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

	// Start from a rotating offset so equal-load lanes share traffic evenly.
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
	if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		return false
	}
	return true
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

// WrapReadWriteCloser preserves io.ReadWriteCloser when http.Response.Body is a
// 101 Switching Protocols upgraded stream (Go httputil.ReverseProxy checks this!).
func wrapUpgradedBody(body io.ReadCloser, onClose func()) io.ReadCloser {
	if rwc, ok := body.(io.ReadWriteCloser); ok {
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
