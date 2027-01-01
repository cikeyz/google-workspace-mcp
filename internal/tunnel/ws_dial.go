package tunnel

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/websocket"
)

const (
	wsConnectTimeout   = 5 * time.Second
	wsHandshakeTimeout = 10 * time.Second
)

// WSDialer opens binary WebSockets to Cloudflare Access over TLS-raced IPv4 edges.
type WSDialer struct {
	Picker       *EdgePicker
	Host         string
	ClientID     string
	ClientSecret string
	Log          *FileLogger
}

// Dial opens a binary WebSocket connection directly to a TLS-raced Cloudflare IPv4 edge.
func (d *WSDialer) Dial(ctx context.Context) (net.Conn, error) {
	edge, err := d.Picker.Pick(ctx)
	if err != nil {
		return nil, err
	}

	netDialer := &net.Dialer{
		Timeout:   wsConnectTimeout,
		KeepAlive: 15 * time.Second,
	}
	rawConn, err := netDialer.DialContext(ctx, "tcp4", net.JoinHostPort(edge, "443"))
	if err != nil {
		d.Picker.Invalidate(edge)
		return nil, fmt.Errorf("dial edge %s: %w", edge, err)
	}
	if tcp, ok := rawConn.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(15 * time.Second)
	}

	tlsConn := tls.Client(rawConn, &tls.Config{
		ServerName: d.Host,
		MinVersion: tls.VersionTLS12,
	})

	hsCtx, cancel := context.WithTimeout(ctx, wsHandshakeTimeout)
	defer cancel()
	if err := tlsConn.HandshakeContext(hsCtx); err != nil {
		_ = rawConn.Close()
		d.Picker.Invalidate(edge)
		return nil, fmt.Errorf("tls handshake %s: %w", edge, err)
	}

	wsCfg, err := websocket.NewConfig("wss://"+d.Host+"/", "https://"+d.Host+"/")
	if err != nil {
		_ = rawConn.Close()
		return nil, fmt.Errorf("websocket config: %w", err)
	}
	wsCfg.Header = http.Header{
		"CF-Access-Client-Id":     []string{d.ClientID},
		"CF-Access-Client-Secret": []string{d.ClientSecret},
	}

	// Interrupt synchronous websocket.NewClient immediately on context cancel or timeout.
	stopInterrupt := context.AfterFunc(hsCtx, func() {
		_ = rawConn.SetDeadline(time.Now())
		_ = rawConn.Close()
	})
	if deadline, ok := hsCtx.Deadline(); ok {
		_ = rawConn.SetDeadline(deadline)
	}
	wsConn, err := websocket.NewClient(wsCfg, tlsConn)
	stopInterrupt()
	if err != nil {
		_ = rawConn.Close()
		if ctx.Err() == nil {
			d.Picker.Invalidate(edge)
		}
		return nil, fmt.Errorf("websocket handshake %s: %w", edge, err)
	}
	if err := ctx.Err(); err != nil {
		_ = rawConn.Close()
		return nil, err
	}
	_ = rawConn.SetDeadline(time.Time{})
	wsConn.PayloadType = websocket.BinaryFrame

	d.Log.Printf("relay: using %s", edge)
	return newTrackedEdgeConn(wsConn, rawConn, edge, d.Picker), nil
}

// trackedEdgeConn wraps a WebSocket net.Conn alongside its raw TCP socket so
// Close() never deadlocks behind a blocked x/net/websocket wio.Lock() write.
type trackedEdgeConn struct {
	net.Conn
	rawConn   net.Conn
	edge      string
	picker    *EdgePicker
	closed    atomic.Bool
	closeOnce sync.Once
}

func newTrackedEdgeConn(wsConn, rawConn net.Conn, edge string, picker *EdgePicker) *trackedEdgeConn {
	return &trackedEdgeConn{
		Conn:    wsConn,
		rawConn: rawConn,
		edge:    edge,
		picker:  picker,
	}
}

func (c *trackedEdgeConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil && !c.closed.Load() && c.picker != nil {
		c.picker.Invalidate(c.edge)
	}
	return n, err
}

func (c *trackedEdgeConn) Write(b []byte) (int, error) {
	n, err := c.Conn.Write(b)
	if err != nil && !c.closed.Load() && c.picker != nil {
		c.picker.Invalidate(c.edge)
	}
	return n, err
}

func (c *trackedEdgeConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		// Expire and close the underlying TCP socket first so any blocked ws.Write
		// holding websocket.Conn.wio unwinds immediately instead of deadlocking Close().
		if c.rawConn != nil {
			_ = c.rawConn.SetDeadline(time.Now())
			err = c.rawConn.Close()
		}
		if wsErr := c.Conn.Close(); err == nil {
			err = wsErr
		}
	})
	return err
}
