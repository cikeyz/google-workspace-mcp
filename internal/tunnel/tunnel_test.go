package tunnel

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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
	defer cancel()
	_, ln, err := StartHTTPProxy(ctx, "test", 0, func() []ProxyLane { return []ProxyLane{lane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()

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

	if lane.InFlight() != 0 {
		t.Fatalf("expected inFlight=0, got %d", lane.InFlight())
	}
}

func TestProxySSEFlushAndClientAbort(t *testing.T) {
	backendAborted := make(chan struct{}, 1)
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

		time.Sleep(400 * time.Millisecond)
		_, _ = io.WriteString(w, "data: chunk2\n\n")
		flusher.Flush()
	}))
	defer backend.Close()

	lane := newMockLane("sse#1", backend.Listener.Addr().String(), 0)
	defer lane.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, ln, err := StartHTTPProxy(ctx, "sse", 0, func() []ProxyLane { return []ProxyLane{lane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()

	// Healthy SSE flushes chunk1 before the 400ms gap and completes chunk2.
	t0 := time.Now()
	resp, err := http.Get(baseURL + "/stream")
	if err != nil {
		t.Fatalf("sse get: %v", err)
	}
	rd := bufio.NewReader(resp.Body)
	line1, err := rd.ReadString('\n')
	if err != nil || strings.TrimSpace(line1) != "data: chunk1" {
		t.Fatalf("chunk1 failed: %q %v", line1, err)
	}
	if elapsed := time.Since(t0); elapsed > 250*time.Millisecond {
		t.Fatalf("expected immediate SSE flush (<250ms), took %v", elapsed)
	}
	rest, _ := io.ReadAll(rd)
	_ = resp.Body.Close()
	if !strings.Contains(string(rest), "data: chunk2") {
		t.Fatalf("missing chunk2 in %q", string(rest))
	}

	// Client abort cancels upstream handler promptly.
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
	if lane.InFlight() != 0 {
		t.Fatalf("expected inFlight=0 after abort, got %d", lane.InFlight())
	}
}

func TestProxyPostNeverRetriedAndSafeGetFailsOver(t *testing.T) {
	var postCount atomic.Int32
	dropServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/warm" {
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.Method == http.MethodPost {
			_, _ = io.ReadAll(r.Body)
			postCount.Add(1)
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
	defer cancel()
	_, ln1, err := StartHTTPProxy(ctx, "post-test", 0, func() []ProxyLane { return []ProxyLane{laneDrop} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	url1 := "http://" + ln1.Addr().String()

	// Warm socket then POST -> backend reads full body and drops socket -> MUST NOT retry!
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

	// Safe GET fails over cleanly from a dead sibling port to a healthy sibling.
	deadLn, _ := net.Listen("tcp4", "127.0.0.1:0")
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	deadLane := newMockLane("dead#1", deadAddr, 0)
	liveLane := newMockLane("live#2", healthyServer.Listener.Addr().String(), 0)
	defer deadLane.Close()
	defer liveLane.Close()

	_, ln2, err := StartHTTPProxy(ctx, "failover", 0, func() []ProxyLane { return []ProxyLane{deadLane, liveLane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy failover: %v", err)
	}
	url2 := "http://" + ln2.Addr().String()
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
}

func TestProxyUpgrade101Passthrough(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
		_, _ = io.Copy(conn, rw)
	}))
	defer backend.Close()

	lane := newMockLane("upg#1", backend.Listener.Addr().String(), 0)
	defer lane.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, ln, err := StartHTTPProxy(ctx, "upg", 0, func() []ProxyLane { return []ProxyLane{lane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}

	conn, err := net.Dial("tcp4", ln.Addr().String())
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

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) && lane.InFlight() != 0 {
		time.Sleep(15 * time.Millisecond)
	}
	if lane.InFlight() != 0 {
		t.Fatalf("upgrade leaked inFlight=%d", lane.InFlight())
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
	defer cancel()
	_, ln, err := StartHTTPProxy(proxyCtx, "timeout", 0, func() []ProxyLane { return []ProxyLane{lane} }, nil)
	if err != nil {
		t.Fatalf("StartHTTPProxy: %v", err)
	}
	resp, err := http.Get("http://" + ln.Addr().String() + "/hang")
	if err != nil {
		t.Fatalf("hang get: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 on header timeout, got %d", resp.StatusCode)
	}
}

func TestEdgePickerDeadlineCacheAndEpoch(t *testing.T) {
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

	// Local TLS server tests dedup, cache, and invalidate.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer tlsSrv.Close()
	u, _ := url.Parse(tlsSrv.URL)
	_, portStr, _ := net.SplitHostPort(u.Host)
	var port int
	_, _ = fmt.Sscanf(portStr, "%d", &port)

	picker := NewEdgePicker(EdgePickerOptions{
		Edges:              []string{"192.0.2.1", "127.0.0.1"},
		ServerName:         "example.com",
		Port:               port,
		Handshakes:         2,
		Deadline:           2 * time.Second,
		CacheTTL:           10 * time.Second,
		InsecureSkipVerify: true,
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

	// Cached hit should be near-instant (<5ms).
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

func TestRelayBidirectionalCopy(t *testing.T) {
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
	defer cancel()
	relayLn, err := StartRelay(ctx, 0, func(dialCtx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(dialCtx, "tcp4", echoLn.Addr().String())
	}, nil)
	if err != nil {
		t.Fatalf("StartRelay: %v", err)
	}

	client, err := net.Dial("tcp4", relayLn.Addr().String())
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer client.Close()
	payload := "relay-test-payload\n"
	_, _ = io.WriteString(client, payload)
	got, err := bufio.NewReader(client).ReadString('\n')
	if err != nil || got != payload {
		t.Fatalf("relay echo got %q err=%v", got, err)
	}
}

func TestIsFatalAuthError(t *testing.T) {
	if !isFatalAuthError(errors.New("ssh: handshake failed: ssh: unable to authenticate, attempted methods [none publickey]")) {
		t.Fatal("expected unable to authenticate to be fatal")
	}
	if !isFatalAuthError(&knownhosts.KeyError{}) {
		t.Fatal("expected knownhosts.KeyError to be fatal")
	}
	if isFatalAuthError(io.EOF) || isFatalAuthError(errors.New("dial tcp: i/o timeout")) {
		t.Fatal("transient errors must not trigger fatal auth halt")
	}
}
