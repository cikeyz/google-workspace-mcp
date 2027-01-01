package tunnel

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"
)

const (
	defaultEdgeHandshakes = 2
	defaultEdgeDeadline   = 4500 * time.Millisecond
	defaultEdgeCacheTTL   = 20 * time.Second
)

// EdgePickerOptions configures TLS-raced Cloudflare edge selection.
type EdgePickerOptions struct {
	Edges      []string
	ServerName string
	Port       int // default 443
	Handshakes int // default 2
	Deadline   time.Duration
	CacheTTL   time.Duration
	RootCAs    *x509.CertPool // optional custom trust pool (nil uses system roots)
	Log        *FileLogger
}

// EdgePicker races candidate IPv4 edges with verified TLS handshakes, deduplicates
// concurrent races, pins resolved hostnames to IPv4, and caches the winner briefly.
type EdgePicker struct {
	edges      []string
	serverName string
	port       int
	handshakes int
	deadline   time.Duration
	cacheTTL   time.Duration
	rootCAs    *x509.CertPool
	log        *FileLogger

	mu        sync.Mutex
	cached    string
	expiresAt time.Time
	epoch     uint64
	inflight  *edgeRaceCall
}

type edgeRaceCall struct {
	done   chan struct{}
	cancel context.CancelFunc
	epoch  uint64
	edge   string
	err    error
}

// NewEdgePicker creates an EdgePicker with deduplicated candidates and defaults.
func NewEdgePicker(opts EdgePickerOptions) *EdgePicker {
	seen := make(map[string]struct{}, len(opts.Edges))
	edges := make([]string, 0, len(opts.Edges))
	for _, raw := range opts.Edges {
		e := strings.TrimSpace(raw)
		if e == "" {
			continue
		}
		if _, dup := seen[e]; dup {
			continue
		}
		seen[e] = struct{}{}
		edges = append(edges, e)
	}
	port := opts.Port
	if port <= 0 {
		port = 443
	}
	handshakes := opts.Handshakes
	if handshakes <= 0 {
		handshakes = defaultEdgeHandshakes
	}
	deadline := opts.Deadline
	if deadline <= 0 {
		deadline = defaultEdgeDeadline
	}
	cacheTTL := opts.CacheTTL
	if cacheTTL == 0 {
		cacheTTL = defaultEdgeCacheTTL
	}
	return &EdgePicker{
		edges:      edges,
		serverName: opts.ServerName,
		port:       port,
		handshakes: handshakes,
		deadline:   deadline,
		cacheTTL:   cacheTTL,
		rootCAs:    opts.RootCAs,
		log:        opts.Log,
	}
}

// Invalidate bumps the cache epoch, detaches any stale in-flight race so new
// callers start fresh, and clears the cached edge if empty or matching.
func (p *EdgePicker) Invalidate(edge string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.epoch++
	p.inflight = nil
	if p.cached == "" {
		return
	}
	if edge == "" || p.cached == edge {
		p.cached = ""
		p.expiresAt = time.Time{}
	}
}

// Pick returns a cached IPv4 edge or shares an in-flight TLS handshake race.
func (p *EdgePicker) Pick(ctx context.Context) (string, error) {
	p.mu.Lock()
	if p.cached != "" && time.Now().Before(p.expiresAt) {
		edge := p.cached
		p.mu.Unlock()
		return edge, nil
	}
	if call := p.inflight; call != nil {
		p.mu.Unlock()
		select {
		case <-call.done:
			return call.edge, call.err
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}

	raceCtx, cancel := context.WithTimeout(context.Background(), p.deadline)
	call := &edgeRaceCall{
		done:   make(chan struct{}),
		cancel: cancel,
		epoch:  p.epoch,
	}
	p.inflight = call
	p.mu.Unlock()

	go func() {
		defer cancel()
		edge, err := p.raceOnce(raceCtx)

		p.mu.Lock()
		call.edge = edge
		call.err = err
		if err == nil && p.cacheTTL > 0 && p.epoch == call.epoch {
			p.cached = edge
			p.expiresAt = time.Now().Add(p.cacheTTL)
		}
		if p.inflight == call {
			p.inflight = nil
		}
		close(call.done)
		p.mu.Unlock()
	}()

	select {
	case <-call.done:
		return call.edge, call.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (p *EdgePicker) raceOnce(parent context.Context) (string, error) {
	if len(p.edges) == 0 {
		return "", errors.New("no edges configured")
	}

	raceCtx, cancel := context.WithCancel(parent)
	defer cancel()

	type outcome struct {
		candidate string
		ip        string
		err       error
	}

	results := make(chan outcome, len(p.edges))
	for _, cand := range p.edges {
		candidate := cand
		go func() {
			ip, err := p.probeCandidate(raceCtx, candidate)
			results <- outcome{candidate: candidate, ip: ip, err: err}
		}()
	}

	var errs []string
	for i := 0; i < len(p.edges); i++ {
		res := <-results
		if res.err == nil {
			cancel()
			return res.ip, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", res.candidate, res.err))
	}

	msg := fmt.Sprintf("no Cloudflare edge reachable (%s)", strings.Join(errs, "; "))
	p.log.Printf("edge picker: %s", msg)
	return "", errors.New(msg)
}

func (p *EdgePicker) probeCandidate(ctx context.Context, candidate string) (string, error) {
	var targets []string
	if ip := net.ParseIP(candidate); ip != nil && ip.To4() != nil {
		targets = []string{ip.To4().String()}
	} else {
		ips, err := net.DefaultResolver.LookupIP(ctx, "ip4", candidate)
		if err != nil {
			return "", err
		}
		seen := make(map[string]struct{}, len(ips))
		for _, ip := range ips {
			if v4 := ip.To4(); v4 != nil {
				s := v4.String()
				if _, dup := seen[s]; !dup {
					seen[s] = struct{}{}
					targets = append(targets, s)
				}
			}
		}
		if len(targets) == 0 {
			return "", errors.New("no IPv4 address")
		}
	}

	if len(targets) == 1 {
		if err := p.probeIP(ctx, targets[0]); err != nil {
			return "", err
		}
		return targets[0], nil
	}

	// Race all resolved IPv4 addresses for this hostname so one bad A record never hides healthy ones.
	subCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	type ipRes struct {
		ip  string
		err error
	}
	ch := make(chan ipRes, len(targets))
	for _, t := range targets {
		ip := t
		go func() {
			ch <- ipRes{ip: ip, err: p.probeIP(subCtx, ip)}
		}()
	}
	var errs []string
	for range targets {
		r := <-ch
		if r.err == nil {
			cancel()
			return r.ip, nil
		}
		errs = append(errs, fmt.Sprintf("%s: %v", r.ip, r.err))
	}
	return "", errors.New(strings.Join(errs, ", "))
}

func (p *EdgePicker) probeIP(ctx context.Context, ip string) error {
	addr := net.JoinHostPort(ip, fmt.Sprintf("%d", p.port))
	netDialer := &net.Dialer{Timeout: p.deadline}
	tlsCfg := &tls.Config{
		ServerName: p.serverName,
		MinVersion: tls.VersionTLS12,
		RootCAs:    p.rootCAs,
	}

	for i := 0; i < p.handshakes; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		rawConn, err := netDialer.DialContext(ctx, "tcp4", addr)
		if err != nil {
			return err
		}
		tlsConn := tls.Client(rawConn, tlsCfg)
		err = tlsConn.HandshakeContext(ctx)
		// Close the raw TCP socket directly so Go's 5s TLS close_notify deadline cannot exceed the race deadline.
		_ = rawConn.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
