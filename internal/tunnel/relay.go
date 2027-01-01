package tunnel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// StartRelay binds 127.0.0.1:<port> as a raw TCP-to-WebSocket bridge (shared by
// external tools such as rclone SFTP mounts and interactive ssh).
// The fixed bind also acts as the single-instance lock.
func StartRelay(ctx context.Context, port int, dialer func(context.Context) (net.Conn, error), log *FileLogger) (net.Listener, error) {
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("listen relay 127.0.0.1:%d: %w", port, err)
	}

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	go func() {
		for {
			local, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				log.Printf("relay accept error: %v", err)
				continue
			}
			go bridgeRelayConn(ctx, local, dialer, log)
		}
	}()

	return ln, nil
}

func bridgeRelayConn(ctx context.Context, local net.Conn, dialer func(context.Context) (net.Conn, error), log *FileLogger) {
	if tcp, ok := local.(*net.TCPConn); ok {
		_ = tcp.SetNoDelay(true)
		_ = tcp.SetKeepAlive(true)
		_ = tcp.SetKeepAlivePeriod(15 * time.Second)
	}

	dialCtx, cancel := context.WithTimeout(ctx, wsHandshakeTimeout+wsConnectTimeout)
	remote, err := dialer(dialCtx)
	cancel()
	if err != nil {
		log.Printf("relay: dial failed: %v", err)
		_ = local.Close()
		return
	}

	var closeOnce sync.Once
	closeBoth := func() {
		closeOnce.Do(func() {
			_ = local.Close()
			_ = remote.Close()
		})
	}
	defer closeBoth()

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(remote, local)
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(local, remote)
		done <- struct{}{}
	}()

	select {
	case <-done:
	case <-ctx.Done():
	}
	closeBoth()
	<-done
}
