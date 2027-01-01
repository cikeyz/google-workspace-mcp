package tunnel

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"golang.org/x/net/websocket"
)

const (
	wsConnectTimeout   = 5 * time.Second
	wsHandshakeTimeout = 10 * time.Second
	wsPrematureClose   = 2 * time.Second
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
		_ = tlsConn.Close()
		d.Picker.Invalidate(edge)
		return nil, fmt.Errorf("tls handshake %s: %w", edge, err)
	}

	wsCfg, err := websocket.NewConfig("wss://"+d.Host+"/", "https://"+d.Host+"/")
	if err != nil {
		_ = tlsConn.Close()
		return nil, fmt.Errorf("websocket config: %w", err)
	}
	wsCfg.Header = http.Header{
		"CF-Access-Client-Id":     []string{d.ClientID},
		"CF-Access-Client-Secret": []string{d.ClientSecret},
	}

	if deadline, ok := hsCtx.Deadline(); ok {
		_ = tlsConn.SetDeadline(deadline)
	} else {
		_ = tlsConn.SetDeadline(time.Now().Add(wsHandshakeTimeout))
	}
	wsConn, err := websocket.NewClient(wsCfg, tlsConn)
	if err != nil {
		_ = tlsConn.Close()
		d.Picker.Invalidate(edge)
		return nil, fmt.Errorf("websocket handshake %s: %w", edge, err)
	}
	_ = tlsConn.SetDeadline(time.Time{})
	wsConn.PayloadType = websocket.BinaryFrame

	d.Log.Printf("relay: using %s", edge)
	return &trackedEdgeConn{
		Conn:        wsConn,
		edge:        edge,
		connectedAt: time.Now(),
		picker:      d.Picker,
		log:         d.Log,
	}, nil
}

type trackedEdgeConn struct {
	net.Conn
	edge        string
	connectedAt time.Time
	picker      *EdgePicker
	log         *FileLogger
	closeOnce   sync.Once
}

func (c *trackedEdgeConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		if time.Since(c.connectedAt) < wsPrematureClose {
			c.picker.Invalidate(c.edge)
		}
		err = c.Conn.Close()
	})
	return err
}
