package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

type mockLane struct {
	id       string
	ready    atomic.Bool
	inFlight atomic.Int64
	appTr    *http.Transport
	freshTr  *http.Transport
}

func newMockLane(id string, backendAddr string, headerTimeout time.Duration) *mockLane {
	dial := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp4", backendAddr)
	}
	l := &mockLane{
		id: id,
		appTr: &http.Transport{
			DialContext:           dial,
			MaxIdleConnsPerHost:   8,
			MaxConnsPerHost:       64,
			IdleConnTimeout:       60 * time.Second,
			ResponseHeaderTimeout: headerTimeout,
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
		},
		freshTr: &http.Transport{
			DialContext:           dial,
			DisableKeepAlives:     true,
			MaxConnsPerHost:       16,
			ResponseHeaderTimeout: headerTimeout,
			DisableCompression:    true,
			ForceAttemptHTTP2:     false,
		},
	}
	l.ready.Store(true)
	return l
}

func (m *mockLane) ID() string      { return m.id }
func (m *mockLane) IsReady() bool   { return m.ready.Load() }
func (m *mockLane) InFlight() int64 { return m.inFlight.Load() }
func (m *mockLane) IncInFlight()    { m.inFlight.Add(1) }
func (m *mockLane) DecInFlight()    { m.inFlight.Add(-1) }
func (m *mockLane) RoundTrip(req *http.Request, fresh bool) (*http.Response, error) {
	if fresh {
		return m.freshTr.RoundTrip(req)
	}
	return m.appTr.RoundTrip(req)
}
func (m *mockLane) Close() {
	m.appTr.CloseIdleConnections()
	m.freshTr.CloseIdleConnections()
}

func waitForInFlightZero(t *testing.T, lane ProxyLane, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if lane.InFlight() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected inFlight=0 within %v, got %d", timeout, lane.InFlight())
}

func TestConfigExampleBackwardCompatible(t *testing.T) {
	examplePath := filepath.Join("..", "..", "scripts", "tunnel", "config.example.json")
	cfg, _, err := LoadConfig(examplePath)
	if err != nil {
		t.Fatalf("LoadConfig(config.example.json) failed: %v", err)
	}
	specs, err := cfg.ServiceSpecs()
	if err != nil {
		t.Fatalf("ServiceSpecs failed: %v", err)
	}
	if len(specs) != 1 {
		t.Fatalf("expected 1 spec, got %d", len(specs))
	}
	if specs[0].LocalPort != 8765 || specs[0].RemotePort != 8765 || specs[0].PoolSize != 1 || specs[0].ProbePath != "/" {
		t.Fatalf("unexpected spec: %+v", specs[0])
	}

	// Legacy internalPorts infers PoolSize cleanly.
	cfg.Forwards[0].InternalPorts = []int{18417, 18427}
	specs, err = cfg.ServiceSpecs()
	if err != nil {
		t.Fatalf("ServiceSpecs legacy internalPorts failed: %v", err)
	}
	if specs[0].PoolSize != 2 {
		t.Fatalf("expected inferred poolSize=2, got %d", specs[0].PoolSize)
	}
}

func TestConfigValidationAndPathNormalization(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "tunnel.json")
	raw := `{
		"host": "ssh.example.com",
		"accessClientId": "id",
		"accessClientSecret": "sec",
		"sshUser": "ubuntu",
		"hostKeyAlias": "example-host",
		"identityFile": "keys/id_ed25519",
		"knownHostsFile": "~/.ssh/known_hosts",
		"relayPort": 18322,
		"forwards": [
			{"name": "svc", "localPort": 8765, "remotePort": 8765}
		]
	}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, _, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}
	wantKey := filepath.Join(dir, "keys", "id_ed25519")
	if cfg.IdentityFile != wantKey {
		t.Fatalf("IdentityFile = %q, want %q", cfg.IdentityFile, wantKey)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("UserHomeDir: %v", err)
	}
	wantKH := filepath.Join(home, ".ssh", "known_hosts")
	if cfg.KnownHostsFile != wantKH {
		t.Fatalf("KnownHostsFile = %q, want %q", cfg.KnownHostsFile, wantKH)
	}

	// Reject invalid forward settings.
	badCases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"negative poolSize", func(c *Config) { c.Forwards[0].PoolSize = -1 }},
		{"negative header timeout", func(c *Config) { c.Forwards[0].ResponseHeaderTimeoutMs = -5 }},
		{"invalid probe status", func(c *Config) { c.Forwards[0].ProbeExpectedStatuses = []int{999} }},
		{"invalid legacy internal port", func(c *Config) { c.Forwards[0].InternalPorts = []int{0} }},
		{"duplicate forward name", func(c *Config) {
			c.Forwards = append(c.Forwards, ForwardConfig{Name: "SVC", LocalPort: 8766, RemotePort: 8766})
		}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			copyCfg := cfg
			copyCfg.Forwards = append([]ForwardConfig(nil), cfg.Forwards...)
			tc.mutate(&copyCfg)
			if err := copyCfg.Validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestNormalizeHostKeyAddr(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"203.0.113.10", "203.0.113.10:22"},
		{"vps.example.com", "vps.example.com:22"},
		{"vps.example.com:2222", "vps.example.com:2222"},
		{"[vps.example.com]:2222", "vps.example.com:2222"},
		{"2001:db8::1", "[2001:db8::1]:22"},
		{"[2001:db8::1]", "[2001:db8::1]:22"},
		{"[2001:db8::1]:2222", "[2001:db8::1]:2222"},
	}
	for _, tc := range valid {
		got, err := NormalizeHostKeyAddr(tc.in)
		if err != nil {
			t.Fatalf("NormalizeHostKeyAddr(%q) unexpected err: %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("NormalizeHostKeyAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{"", "   ", "[not-an-ip]", "host:99999", "host:0", ":22", "bad[host"}
	for _, in := range invalid {
		if got, err := NormalizeHostKeyAddr(in); err == nil {
			t.Fatalf("NormalizeHostKeyAddr(%q) expected error, got %q", in, got)
		}
	}
}

func TestProxyKeepAliveReuseAndProtocolHygiene(t *testing.T) {
	var connCount atomic.Int32
	backend := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ping":
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "pong")
		case "/headers":
			if r.Header.Get("X-Custom-Hop") != "" {
				http.Error(w, "hop-by-hop leaked", http.StatusBadRequest)
				return
			}
			if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("X-MCP-Session") != "s1" {
				http.Error(w, "auth/mcp header missing", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, r.Host)
		case "/204":
			w.WriteHeader(http.StatusNoContent)
		case "/head":
			w.Header().Set("Content-Length", "500")
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	backend.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connCount.Add(1)
		}
	}
	backend.Start()
	defer backend.Close()

	lane := newMockLane("mock#1", backend.Listener.Addr().String(), 0)
	defer lane.Close()

	ctx, cancel := context.WithCancel(context.Background())
	handle, err := StartHTTPProxy(ctx, "test", 0, func() []ProxyLane { return []ProxyLane{lane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	defer func() {
		cancel()
		handle.Wait()
	}()
	baseURL := "http://" + handle.Listener.Addr().String()

	// 20 sequential Connection: close client requests should reuse <=2 backend TCP sockets.
	for i := 0; i < 20; i++ {
		client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := client.Get(baseURL + "/ping")
		if err != nil {
			t.Fatalf("req %d failed: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "pong" {
			t.Fatalf("req %d got %d %q", i, resp.StatusCode, string(body))
		}
	}
	if got := connCount.Load(); got > 2 {
		t.Fatalf("expected <=2 backend connections via keep-alive pool, got %d", got)
	}

	// Hop-by-hop stripping + header preservation.
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/headers", nil)
	req.Host = "custom.local:8765"
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("X-MCP-Session", "s1")
	req.Header.Set("Connection", "close, X-Custom-Hop")
	req.Header.Set("X-Custom-Hop", "drop-me")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("headers req failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "custom.local:8765" {
		t.Fatalf("headers check failed: %d %q", resp.StatusCode, string(body))
	}

	// 204 and HEAD.
	r204, err := http.Get(baseURL + "/204")
	if err != nil {
		t.Fatalf("204 failed: %v", err)
	}
	_ = r204.Body.Close()
	if r204.StatusCode != 204 {
		t.Fatalf("expected 204, got %d", r204.StatusCode)
	}

	rHead, err := http.Head(baseURL + "/head")
	if err != nil {
		t.Fatalf("HEAD failed: %v", err)
	}
	_ = rHead.Body.Close()
	if rHead.StatusCode != 200 || rHead.Header.Get("Content-Length") != "500" {
		t.Fatalf("HEAD got %d CL=%q", rHead.StatusCode, rHead.Header.Get("Content-Length"))
	}

	waitForInFlightZero(t, lane, time.Second)
}

func TestProxySSEFlushAndClientAbort(t *testing.T) {
	backendAborted := make(chan struct{}, 1)
	releaseChunk2 := make(chan struct{})
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: chunk1\n\n")
		flusher.Flush()

		if r.URL.Path == "/abort" {
			<-r.Context().Done()
			select {
			case backendAborted <- struct{}{}:
			default:
			}
			return
		}

		select {
		case <-releaseChunk2:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, "data: chunk2\n\n")
		flusher.Flush()
	}))
	defer backend.Close()

	lane := newMockLane("sse#1", backend.Listener.Addr().String(), 0)
	defer lane.Close()

	ctx, cancel := context.WithCancel(context.Background())
	handle, err := StartHTTPProxy(ctx, "sse", 0, func() []ProxyLane { return []ProxyLane{lane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	defer func() {
		cancel()
		handle.Wait()
	}()
	baseURL := "http://" + handle.Listener.Addr().String()

	// Healthy SSE must flush chunk1 BEFORE the backend is even allowed to emit chunk2.
	resp, err := http.Get(baseURL + "/stream")
	if err != nil {
		t.Fatalf("sse get: %v", err)
	}
	rd := bufio.NewReader(resp.Body)
	line1, err := rd.ReadString('\n')
	if err != nil || strings.TrimSpace(line1) != "data: chunk1" {
		close(releaseChunk2)
		t.Fatalf("chunk1 failed: %q %v", line1, err)
	}
	close(releaseChunk2)
	rest, _ := io.ReadAll(rd)
	_ = resp.Body.Close()
	if !strings.Contains(string(rest), "data: chunk2") {
		t.Fatalf("missing chunk2 in %q", string(rest))
	}

	// Client abort cancels upstream handler promptly and decrements inFlight.
	abortCtx, abortCancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(abortCtx, http.MethodGet, baseURL+"/abort", nil)
	abortResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("sse abort get: %v", err)
	}
	_, _ = bufio.NewReader(abortResp.Body).ReadString('\n')
	abortCancel()
	_ = abortResp.Body.Close()

	select {
	case <-backendAborted:
	case <-time.After(1 * time.Second):
		t.Fatal("backend SSE handler did not observe client abort within 1s")
	}
	waitForInFlightZero(t, lane, time.Second)
}

func TestProxyPostNeverRetriedAndSafeGetFailsOver(t *testing.T) {
	var postCount atomic.Int32
	var keyedPostCount atomic.Int32
	var sawKeyHeader atomic.Bool
	dropServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodPost {
			_, _ = io.ReadAll(r.Body)
			if r.URL.Path == "/keyed" {
				if r.Header.Get("Idempotency-Key") == "k-123" {
					sawKeyHeader.Store(true)
				}
				keyedPostCount.Add(1)
			} else {
				postCount.Add(1)
			}
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("hijacker unsupported")
				return
			}
			conn, _, err := hj.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer dropServer.Close()

	healthyServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "from-sibling")
	}))
	defer healthyServer.Close()

	laneDrop := newMockLane("lane#1", dropServer.Listener.Addr().String(), 0)
	defer laneDrop.Close()

	ctx, cancel := context.WithCancel(context.Background())
	h1, err := StartHTTPProxy(ctx, "post-test", 0, func() []ProxyLane { return []ProxyLane{laneDrop} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	defer func() {
		cancel()
		h1.Wait()
	}()
	url1 := "http://" + h1.Listener.Addr().String()

	// Warm socket then POST with body -> backend reads full body and drops socket -> MUST NOT retry.
	warmResp, err := http.Get(url1 + "/warm")
	if err != nil {
		t.Fatalf("warm: %v", err)
	}
	_ = warmResp.Body.Close()

	postResp, err := http.Post(url1+"/mutate", "application/json", bytes.NewBufferString(`{"a":1}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	_ = postResp.Body.Close()
	if postResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on dropped POST, got %d", postResp.StatusCode)
	}
	if got := postCount.Load(); got != 1 {
		t.Fatalf("RFC 9110 violation: POST was replayed %d times, expected 1", got)
	}

	// Warm socket then bodyless POST with Idempotency-Key -> MUST NOT be replayed by http.Transport either.
	warmResp2, err := http.Get(url1 + "/warm")
	if err != nil {
		t.Fatalf("warm2: %v", err)
	}
	_ = warmResp2.Body.Close()

	keyedReq, _ := http.NewRequest(http.MethodPost, url1+"/keyed", nil)
	keyedReq.Header.Set("Idempotency-Key", "k-123")
	keyedResp, err := http.DefaultClient.Do(keyedReq)
	if err != nil {
		t.Fatalf("keyed post: %v", err)
	}
	_ = keyedResp.Body.Close()
	if keyedResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("expected 502 on dropped keyed POST, got %d", keyedResp.StatusCode)
	}
	if !sawKeyHeader.Load() {
		t.Fatal("Idempotency-Key header was not forwarded to backend")
	}
	if got := keyedPostCount.Load(); got != 1 {
		t.Fatalf("RFC 9110 violation: bodyless keyed POST was replayed %d times, expected 1", got)
	}

	// Safe GET fails over cleanly from a dead sibling port to a healthy sibling.
	deadLn, _ := net.Listen("tcp4", "127.0.0.1:0")
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	deadLane := newMockLane("dead#1", deadAddr, 0)
	liveLane := newMockLane("live#2", healthyServer.Listener.Addr().String(), 0)
	defer deadLane.Close()
	defer liveLane.Close()

	h2, err := StartHTTPProxy(ctx, "failover", 0, func() []ProxyLane { return []ProxyLane{deadLane, liveLane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy failover: %v", err)
	}
	defer func() {
		cancel()
		h2.Wait()
	}()
	url2 := "http://" + h2.Listener.Addr().String()
	for i := 0; i < 6; i++ {
		resp, err := http.Get(url2 + "/ok")
		if err != nil {
			t.Fatalf("failover req %d err: %v", i, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != 200 || string(body) != "from-sibling" {
			t.Fatalf("failover req %d got %d %q", i, resp.StatusCode, string(body))
		}
	}

	// Non-websocket Upgrade GET is excluded from safe retry AND never replayed on a warmed socket.
	upgReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/upg", nil)
	upgReq.Header.Set("Connection", "Upgrade")
	upgReq.Header.Set("Upgrade", "echo")
	if isSafeBodylessHTTP(upgReq) {
		t.Fatal("GET with Upgrade: echo must not be classified as retryable safe HTTP")
	}

	var upgCount atomic.Int32
	upgDropSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			w.WriteHeader(http.StatusOK)
			return
		}
		upgCount.Add(1)
		hj, ok := w.(http.Hijacker)
		if ok {
			if c, _, err := hj.Hijack(); err == nil {
				_ = c.Close()
			}
		}
	}))
	defer upgDropSrv.Close()
	upgLane := newMockLane("upg-drop#1", upgDropSrv.Listener.Addr().String(), 0)
	defer upgLane.Close()
	h3, err := StartHTTPProxy(ctx, "upg-noreplay", 0, func() []ProxyLane { return []ProxyLane{upgLane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy upg-noreplay: %v", err)
	}
	defer func() {
		cancel()
		h3.Wait()
	}()
	url3 := "http://" + h3.Listener.Addr().String()
	w3, err := http.Get(url3 + "/warm")
	if err != nil {
		t.Fatalf("warm3: %v", err)
	}
	_ = w3.Body.Close()

	rawUpgConn, err := net.Dial("tcp4", h3.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial upg-noreplay: %v", err)
	}
	_, _ = io.WriteString(rawUpgConn, "GET /echo HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	upgStatus, _ := bufio.NewReader(rawUpgConn).ReadString('\n')
	_ = rawUpgConn.Close()
	if !strings.HasPrefix(upgStatus, "HTTP/1.1 502 ") {
		t.Fatalf("dropped Upgrade expected 502, got %q", upgStatus)
	}
	if got := upgCount.Load(); got != 1 {
		t.Fatalf("Upgrade GET was replayed %d times, expected 1", got)
	}
	waitForInFlightZero(t, upgLane, time.Second)
}

func TestProxyUpgrade101HalfCloseAndMismatchGuard(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mismatch" {
			hj := w.(http.Hijacker)
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: wrong-proto\r\n\r\n")
			_ = rw.Flush()
			// Hold socket open briefly to confirm proxy closes it immediately without leaking.
			_, _ = io.Copy(io.Discard, rw)
			return
		}
		if !strings.EqualFold(r.Header.Get("Upgrade"), "echo") {
			http.Error(w, "denied", http.StatusForbidden)
			return
		}
		hj := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
		_ = rw.Flush()

		if r.URL.Path == "/halfclose" {
			// Read until client sends TCP FIN (CloseWrite), then send trailing bytes back.
			got, _ := io.ReadAll(rw)
			_, _ = io.WriteString(conn, "trailing:"+string(got))
			return
		}
		_, _ = io.Copy(conn, rw)
	}))
	defer backend.Close()

	lane := newMockLane("upg#1", backend.Listener.Addr().String(), 0)
	defer lane.Close()

	ctx, cancel := context.WithCancel(context.Background())
	handle, err := StartHTTPProxy(ctx, "upg", 0, func() []ProxyLane { return []ProxyLane{lane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	defer func() {
		cancel()
		handle.Wait()
	}()

	// 1. Standard 101 echo passthrough.
	conn, err := net.Dial("tcp4", handle.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	_, _ = io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	rd := bufio.NewReader(conn)
	statusLine, err := rd.ReadString('\n')
	if err != nil || !strings.HasPrefix(statusLine, "HTTP/1.1 101 ") {
		t.Fatalf("expected 101, got %q err=%v", statusLine, err)
	}
	for {
		line, err := rd.ReadString('\n')
		if err != nil {
			t.Fatalf("reading upgrade headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	_, _ = io.WriteString(conn, "hello-upgrade\n")
	echoed, err := rd.ReadString('\n')
	if err != nil || echoed != "hello-upgrade\n" {
		t.Fatalf("expected echoed payload, got %q err=%v", echoed, err)
	}
	_ = conn.Close()
	waitForInFlightZero(t, lane, time.Second)

	// 2. TCP half-close (CloseWrite) preserves trailing backend-to-client bytes.
	hcConn, err := net.Dial("tcp4", handle.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial halfclose: %v", err)
	}
	_, _ = io.WriteString(hcConn, "GET /halfclose HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	hcRd := bufio.NewReader(hcConn)
	hcStatus, err := hcRd.ReadString('\n')
	if err != nil || !strings.HasPrefix(hcStatus, "HTTP/1.1 101 ") {
		t.Fatalf("halfclose expected 101, got %q err=%v", hcStatus, err)
	}
	for {
		line, err := hcRd.ReadString('\n')
		if err != nil {
			t.Fatalf("halfclose headers: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	_, _ = io.WriteString(hcConn, "ping-fin")
	if tcp, ok := hcConn.(*net.TCPConn); ok {
		_ = tcp.CloseWrite()
	}
	trailing, err := io.ReadAll(hcRd)
	_ = hcConn.Close()
	if err != nil || string(trailing) != "trailing:ping-fin" {
		t.Fatalf("half-close trailing response = %q err=%v, want %q", string(trailing), err, "trailing:ping-fin")
	}
	waitForInFlightZero(t, lane, time.Second)

	// 3. Mismatched 101 Upgrade token returns 502 and does NOT leak inFlight.
	mmConn, err := net.Dial("tcp4", handle.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial mismatch: %v", err)
	}
	_, _ = io.WriteString(mmConn, "GET /mismatch HTTP/1.1\r\nHost: 127.0.0.1\r\nConnection: Upgrade\r\nUpgrade: echo\r\n\r\n")
	mmRd := bufio.NewReader(mmConn)
	mmStatus, err := mmRd.ReadString('\n')
	_ = mmConn.Close()
	if err != nil || !strings.HasPrefix(mmStatus, "HTTP/1.1 502 ") {
		t.Fatalf("mismatched 101 expected 502, got %q err=%v", mmStatus, err)
	}
	waitForInFlightZero(t, lane, time.Second)

	// 4. Non-ASCII Upgrade tokens (Kelvin sign, Unicode NBSP) must be rejected by
	// validateUpgradeResponse even when resp.Body is a valid io.ReadWriteCloser.
	badTokens := []string{"websoc\u212aet", "websocket\u00a0", "\u00a0websocket"}
	for _, tok := range badTokens {
		p1, p2 := net.Pipe()
		badReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/ws", nil)
		badReq.Header.Set("Connection", "Upgrade")
		badReq.Header.Set("Upgrade", "websocket")
		badResp := &http.Response{
			StatusCode: http.StatusSwitchingProtocols,
			Header: http.Header{
				"Connection": []string{"Upgrade"},
				"Upgrade":    []string{tok},
			},
			Body: p1,
		}
		err := validateUpgradeResponse(badReq, badResp)
		_ = p1.Close()
		_ = p2.Close()
		if err == nil {
			t.Fatalf("expected validateUpgradeResponse to reject Upgrade token %q", tok)
		}
	}
	// Sanity check: valid ASCII case-insensitive match with ReadWriteCloser passes.
	okP1, okP2 := net.Pipe()
	okReq, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/ws", nil)
	okReq.Header.Set("Connection", "Upgrade")
	okReq.Header.Set("Upgrade", "websocket")
	okResp := &http.Response{
		StatusCode: http.StatusSwitchingProtocols,
		Header: http.Header{
			"Connection": []string{"Upgrade"},
			"Upgrade":    []string{"WebSocket"},
		},
		Body: okP1,
	}
	okErr := validateUpgradeResponse(okReq, okResp)
	_ = okP1.Close()
	_ = okP2.Close()
	if okErr != nil {
		t.Fatalf("expected valid ASCII Upgrade token to pass, got %v", okErr)
	}
}

func TestProbeHTTPAndHeaderTimeout(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/307":
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/401":
			w.WriteHeader(http.StatusUnauthorized)
		case "/429":
			w.WriteHeader(http.StatusTooManyRequests)
		case "/500":
			w.WriteHeader(http.StatusInternalServerError)
		case "/hang":
			time.Sleep(600 * time.Millisecond)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer backend.Close()

	lane := newMockLane("probe#1", backend.Listener.Addr().String(), 200*time.Millisecond)
	defer lane.Close()

	ctx := context.Background()
	for _, path := range []string{"/ok", "/307", "/401", "/429"} {
		if !ProbeHTTP(ctx, lane.appTr, path, nil, time.Second) {
			t.Fatalf("default ProbeHTTP expected true for %s", path)
		}
	}
	if ProbeHTTP(ctx, lane.appTr, "/500", nil, time.Second) {
		t.Fatal("default ProbeHTTP expected false for /500")
	}
	if ProbeHTTP(ctx, lane.appTr, "/401", []int{200}, time.Second) {
		t.Fatal("allowlist [200] expected false for /401")
	}

	// ResponseHeaderTimeout produces 504 Gateway Timeout on hung backend.
	proxyCtx, cancel := context.WithCancel(context.Background())
	handle, err := StartHTTPProxy(proxyCtx, "timeout", 0, func() []ProxyLane { return []ProxyLane{lane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	defer func() {
		cancel()
		handle.Wait()
	}()
	resp, err := http.Get("http://" + handle.Listener.Addr().String() + "/hang")
	if err != nil {
		t.Fatalf("hang get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 on header timeout, got %d", resp.StatusCode)
	}
}

func TestEdgePickerDeadlineCacheAndCertValidation(t *testing.T) {
	// Dead RFC 5737 IPs must respect deadline promptly.
	deadPicker := NewEdgePicker(EdgePickerOptions{
		Edges:      []string{"192.0.2.1", "198.51.100.1"},
		ServerName: "example.invalid",
		Deadline:   400 * time.Millisecond,
	})
	t0 := time.Now()
	_, err := deadPicker.Pick(context.Background())
	if err == nil {
		t.Fatal("expected dead edge race to fail")
	}
	if elapsed := time.Since(t0); elapsed > 1200*time.Millisecond {
		t.Fatalf("dead edge race exceeded deadline badly: %v", elapsed)
	}

	// Local TLS server tests RootCAs cert verification, dedup, cache, and invalidate.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()
	u, _ := url.Parse(tlsSrv.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	roots := x509.NewCertPool()
	roots.AddCert(tlsSrv.Certificate())

	// Wrong ServerName must reject certificate even with trusted root CA.
	badSNIPicker := NewEdgePicker(EdgePickerOptions{
		Edges:      []string{"127.0.0.1"},
		ServerName: "wrong.example.invalid",
		Port:       port,
		Handshakes: 1,
		Deadline:   time.Second,
		RootCAs:    roots,
	})
	if got, err := badSNIPicker.Pick(context.Background()); err == nil {
		t.Fatalf("expected cert mismatch error, got %q", got)
	}

	picker := NewEdgePicker(EdgePickerOptions{
		Edges:      []string{"192.0.2.1", "127.0.0.1"},
		ServerName: "example.com",
		Port:       port,
		Handshakes: 2,
		Deadline:   2 * time.Second,
		CacheTTL:   10 * time.Second,
		RootCAs:    roots,
	})

	var wg sync.WaitGroup
	winners := make([]string, 5)
	for i := 0; i < 5; i++ {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			edge, err := picker.Pick(context.Background())
			if err != nil {
				t.Errorf("pick %d failed: %v", idx, err)
				return
			}
			winners[idx] = edge
		}()
	}
	wg.Wait()
	for i, w := range winners {
		if w != "127.0.0.1" {
			t.Fatalf("winner[%d] = %q, want 127.0.0.1", i, w)
		}
	}

	// Cached hit should be near-instant.
	t1 := time.Now()
	if got, err := picker.Pick(context.Background()); err != nil || got != "127.0.0.1" {
		t.Fatalf("cached pick failed: %q %v", got, err)
	}
	if time.Since(t1) > 20*time.Millisecond {
		t.Fatalf("expected fast cached hit, took %v", time.Since(t1))
	}

	picker.Invalidate("127.0.0.1")
	if got, err := picker.Pick(context.Background()); err != nil || got != "127.0.0.1" {
		t.Fatalf("post-invalidate pick failed: %q %v", got, err)
	}
}

func TestRelayBidirectionalCopyAndCleanShutdown(t *testing.T) {
	echoLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen echo: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}(c)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	relay, err := StartRelay(ctx, 0, func(dialCtx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dialCtx, "tcp4", echoLn.Addr().String())
	}, nil)
	if err != nil {
		t.Fatalf("StartRelay: %v", err)
	}

	client, err := net.Dial("tcp4", relay.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	payload := "relay-test-payload\n"
	_, _ = io.WriteString(client, payload)
	got, err := bufio.NewReader(client).ReadString('\n')
	if err != nil || got != payload {
		_ = client.Close()
		t.Fatalf("relay echo got %q err=%v", got, err)
	}
	_ = client.Close()

	cancel()
	done := make(chan struct{})
	go func() {
		relay.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relay.Wait() did not return promptly on cancel")
	}
}

// blockingWriteConn simulates x/net/websocket.Conn holding its internal write
// mutex during a stalled Write until the underlying rawConn is closed directly.
type blockingWriteConn struct {
	net.Conn
	wio sync.Mutex
}

func (b *blockingWriteConn) Write(p []byte) (int, error) {
	b.wio.Lock()
	defer b.wio.Unlock()
	return b.Conn.Write(p)
}

func (b *blockingWriteConn) Close() error {
	b.wio.Lock()
	defer b.wio.Unlock()
	return b.Conn.Close()
}

func TestTrackedEdgeConnCloseDoesNotDeadlockBehindBlockedWrite(t *testing.T) {
	rawClient, rawServer := net.Pipe()
	defer rawServer.Close()

	wsSim := &blockingWriteConn{Conn: rawClient}
	tracked := newTrackedEdgeConn(wsSim, rawClient, "104.18.12.15", nil)

	writeStarted := make(chan struct{})
	writeDone := make(chan error, 1)
	go func() {
		close(writeStarted)
		_, err := tracked.Write([]byte("blocked-until-close"))
		writeDone <- err
	}()
	<-writeStarted
	time.Sleep(25 * time.Millisecond)

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- tracked.Close()
	}()

	select {
	case <-closeDone:
	case <-time.After(1 * time.Second):
		t.Fatal("trackedEdgeConn.Close() deadlocked behind blocked Write")
	}
	select {
	case err := <-writeDone:
		if err == nil {
			t.Fatal("expected blocked Write to fail after Close")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("blocked Write did not unwind after Close")
	}
}

func TestRunLogsStartupFailureBeforeLoadConfig(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "startup.log")
	t.Setenv("TUNNEL_LOG_FILE", logPath)
	t.Setenv("TUNNEL_NO_RAISE_PRIORITY", "1")

	badCfgPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badCfgPath, []byte("{not-json"), 0o600); err != nil {
		t.Fatalf("write bad config: %v", err)
	}

	err := Run(context.Background(), badCfgPath)
	if err == nil {
		t.Fatal("expected Run to fail on invalid JSON")
	}
	rawLog, readErr := os.ReadFile(logPath)
	if readErr != nil {
		t.Fatalf("expected startup log to be written under -H=windowsgui, err=%v", readErr)
	}
	if !strings.Contains(string(rawLog), "not started:") {
		t.Fatalf("startup log missing error entry: %q", string(rawLog))
	}
}

func TestFileLoggerRotation(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "nested", "rotate.log")
	logger := &FileLogger{path: logPath, maxBytes: 80}

	logger.Printf("first line that is comfortably longer than eighty bytes to trigger size rotation on next write")
	logger.Printf("second line after rotation")

	backup, err := os.ReadFile(logPath + ".1")
	if err != nil {
		t.Fatalf("expected rotated backup .1 file: %v", err)
	}
	if !strings.Contains(string(backup), "first line") {
		t.Fatalf("backup log missing first line: %q", string(backup))
	}
	cur, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read active log: %v", err)
	}
	if !strings.Contains(string(cur), "second line") {
		t.Fatalf("active log missing second line: %q", string(cur))
	}

	// If backup path is blocked by an existing directory, rotateLocked must NOT truncate the active log.
	dir2 := t.TempDir()
	keepPath := filepath.Join(dir2, "keep.log")
	if err := os.WriteFile(keepPath, []byte("precious diagnostic line\n"), 0o600); err != nil {
		t.Fatalf("write keep.log: %v", err)
	}
	if err := os.Mkdir(keepPath+".1", 0o700); err != nil {
		t.Fatalf("mkdir blocking backup: %v", err)
	}
	// Put a file inside the directory so os.Remove(backup) also fails.
	if err := os.WriteFile(filepath.Join(keepPath+".1", "lock"), []byte("x"), 0o600); err != nil {
		t.Fatalf("write lock file: %v", err)
	}
	keepLogger := &FileLogger{path: keepPath, maxBytes: 1}
	keepLogger.Printf("appended line")
	kept, err := os.ReadFile(keepPath)
	if err != nil {
		t.Fatalf("read keep.log: %v", err)
	}
	if !strings.Contains(string(kept), "precious diagnostic line") {
		t.Fatalf("rotateLocked truncated active log when backup failed: %q", string(kept))
	}
}

func TestIsFatalAuthError(t *testing.T) {
	fatals := []error{
		errors.New("ssh: handshake failed: ssh: unable to authenticate, attempted methods [none publickey]"),
		errors.New(`ssh: handshake failed: ssh: disconnect, reason 2: "Too many authentication failures"`),
		errors.New("ssh: Max auth tries exceeded"),
		&knownhosts.KeyError{},
		&fatalHostKeyError{err: errors.New("custom host key rejection")},
		&ssh.AlgorithmNegotiationError{What: "host key"},
	}
	for _, err := range fatals {
		if !isFatalAuthError(err) {
			t.Fatalf("expected %T (%v) to be fatal auth error", err, err)
		}
	}

	transients := []error{
		nil,
		io.EOF,
		errors.New("dial tcp: i/o timeout"),
		errors.New("ssh: handshake failed: EOF"),
	}
	for _, err := range transients {
		if isFatalAuthError(err) {
			t.Fatalf("transient error %v must not trigger fatal auth halt", err)
		}
	}
}

func newTestEd25519Signer(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("ssh.NewSignerFromKey: %v", err)
	}
	return signer
}

func TestSSHLaneAuthHaltAndShutdown(t *testing.T) {
	hostSigner := newTestEd25519Signer(t)
	clientSigner := newTestEd25519Signer(t)

	// 1. Two lanes sharing one authGate against a rejecting SSH server must attempt auth ONLY ONCE.
	var authAttempts atomic.Int32
	rejectCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			authAttempts.Add(1)
			return nil, errors.New("rejected")
		},
	}
	rejectCfg.AddHostKey(hostSigner)

	rejectLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen reject ssh: %v", err)
	}
	defer rejectLn.Close()
	go func() {
		for {
			c, err := rejectLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc, _, _, err := ssh.NewServerConn(conn, rejectCfg)
				if err == nil {
					_ = sc.Close()
				}
			}(c)
		}
	}()

	gate := newSSHAuthGate()
	dialReject := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp4", rejectLn.Addr().String())
	}
	acceptHostKey := func(_ string, _ net.Addr, _ ssh.PublicKey) error { return nil }
	cfg := Config{SSHUser: "tester"}
	spec := ServiceSpec{Name: "svc", RemotePort: 8765, ProbePath: "/"}

	lane1 := newSSHLane("svc#1", spec, cfg, "127.0.0.1:22", clientSigner, acceptHostKey, dialReject, gate, nil)
	lane2 := newSSHLane("svc#2", spec, cfg, "127.0.0.1:22", clientSigner, acceptHostKey, dialReject, gate, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); lane1.runLoop(ctx) }()
	go func() { defer wg.Done(); lane2.runLoop(ctx) }()
	wg.Wait()

	if !gate.IsHalted() {
		t.Fatal("expected authGate to be halted after auth rejection")
	}
	if got := authAttempts.Load(); got != 1 {
		t.Fatalf("expected exactly 1 auth attempt across both lanes, got %d", got)
	}

	// 2. Accepting SSH server: lane connects, rejects stale generation readiness updates, and shuts down cleanly.
	connected := make(chan struct{}, 1)
	acceptCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
	acceptCfg.AddHostKey(hostSigner)

	acceptLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen accept ssh: %v", err)
	}
	defer acceptLn.Close()
	go func() {
		for {
			c, err := acceptLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				sc, chans, reqs, err := ssh.NewServerConn(conn, acceptCfg)
				if err != nil {
					return
				}
				select {
				case connected <- struct{}{}:
				default:
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					_ = nc.Reject(ssh.Prohibited, "test")
				}
				_ = sc.Wait()
			}(c)
		}
	}()

	gate2 := newSSHAuthGate()
	dialAccept := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp4", acceptLn.Addr().String())
	}
	liveLane := newSSHLane("live#1", spec, cfg, "127.0.0.1:22", clientSigner, acceptHostKey, dialAccept, gate2, nil)
	liveCtx, liveCancel := context.WithCancel(context.Background())
	loopDone := make(chan struct{})
	go func() {
		liveLane.runLoop(liveCtx)
		close(loopDone)
	}()

	select {
	case <-connected:
	case <-time.After(3 * time.Second):
		liveCancel()
		t.Fatal("live lane did not connect to in-process SSH server")
	}

	// Wait briefly until session is published, then verify stale gen cannot mutate ready.
	deadline := time.Now().Add(time.Second)
	var curGen uint64
	for time.Now().Before(deadline) {
		liveLane.mu.Lock()
		if liveLane.session != nil {
			curGen = liveLane.gen
		}
		liveLane.mu.Unlock()
		if curGen > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if curGen == 0 {
		liveCancel()
		t.Fatal("lane session was not published")
	}
	if liveLane.setReadyForGen(curGen+99, true) {
		t.Fatal("stale generation must not be allowed to mark lane ready")
	}
	if liveLane.IsReady() {
		t.Fatal("lane should remain unready after stale generation update")
	}

	// Shutdown via ctx cancel + closeCurrent must exit promptly without hanging.
	liveCancel()
	liveLane.closeCurrent()
	select {
	case <-loopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("lane runLoop hung on shutdown")
	}
}
