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

const relayHalfCloseDrain = 2 * time.Second

// RelayHandle manages the lifecycle of the raw TCP-to-WebSocket relay listener.
type RelayHandle struct {
	Listener net.Listener
	wg       sync.WaitGroup
}

// Wait blocks until the relay accept loop and all active bridged connections exit.
func (h *RelayHandle) Wait() {
	if h != nil {
		h.wg.Wait()
	}
}

// StartRelay binds 127.0.0.1:<port> as a raw TCP-to-WebSocket bridge (shared by
// external tools such as rclone SFTP mounts and interactive ssh).
// The fixed bind also acts as the single-instance lock.
func StartRelay(ctx context.Context, port int, dialer func(context.Context) (net.Conn, error), log *FileLogger) (*RelayHandle, error) {
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return nil, fmt.Errorf("listen relay 127.0.0.1:%d: %w", port, err)
	}

	h := &RelayHandle{Listener: ln}

	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()

	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		backoff := 5 * time.Millisecond
		for {
			local, err := ln.Accept()
			if err != nil {
				if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				log.Printf("relay accept error: %v", err)
				if !sleepContext(ctx, backoff) {
					return
				}
				backoff *= 2
				if backoff > time.Second {
					backoff = time.Second
				}
				continue
			}
			backoff = 5 * time.Millisecond
			h.wg.Add(1)
			go func(conn net.Conn) {
				defer h.wg.Done()
				bridgeRelayConn(ctx, conn, dialer, log)
			}(local)
		}
	}()

	return h, nil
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

	stopCtxClose := context.AfterFunc(ctx, closeBoth)
	defer stopCtxClose()

	var (
		copyWG       sync.WaitGroup
		errLocalToWS error
		errWSToLocal error
	)
	localDone := make(chan struct{})
	remoteDone := make(chan struct{})

	copyWG.Add(2)
	go func() {
		defer copyWG.Done()
		defer close(localDone)
		_, errLocalToWS = io.Copy(remote, local)
	}()
	go func() {
		defer copyWG.Done()
		defer close(remoteDone)
		_, errWSToLocal = io.Copy(local, remote)
		// Propagate remote EOF as TCP half-close so the client can finish draining.
		if tcp, ok := local.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
	}()

	// Wait for the first direction to end, allow a short drain for the reverse direction, then close both.
	select {
	case <-remoteDone:
		select {
		case <-localDone:
		case <-time.After(relayHalfCloseDrain):
		case <-ctx.Done():
		}
	case <-localDone:
		select {
		case <-remoteDone:
		case <-time.After(relayHalfCloseDrain):
		case <-ctx.Done():
		}
	case <-ctx.Done():
	}

	closeBoth()
	copyWG.Wait()

	if err := firstNotableCopyErr(errLocalToWS, errWSToLocal); err != nil && ctx.Err() == nil {
		log.Printf("relay: bridge ended with error: %v", err)
	}
}

func firstNotableCopyErr(errs ...error) error {
	for _, err := range errs {
		if err == nil || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
			continue
		}
		return err
	}
	return nil
}
