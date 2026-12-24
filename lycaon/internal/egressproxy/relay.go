package egressproxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/connio"
)

const relayIdleTimeout = 5 * time.Minute

type activityConn struct {
	net.Conn
	touch func()
}

func (c activityConn) CloseWrite() error {
	return connio.CloseWrite(c.Conn)
}

func (c activityConn) Read(p []byte) (int, error) {
	c.touch()
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.touch()
	}
	return n, err
}

func (c activityConn) Write(p []byte) (int, error) {
	c.touch()
	n, err := c.Conn.Write(p)
	if n > 0 {
		c.touch()
	}
	return n, err
}

// tunnelConn first reads what the client sent together with its CONNECT request.
type tunnelConn struct {
	net.Conn
	reader io.Reader
}

func newTunnelConn(conn net.Conn, buffered *bufio.Reader) tunnelConn {
	return tunnelConn{Conn: conn, reader: connio.EarlyReader(conn, buffered)}
}

func (c tunnelConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

func (c tunnelConn) CloseWrite() error {
	return connio.CloseWrite(c.Conn)
}

func relayHalfClose(ctx context.Context, a, b net.Conn) {
	touch := func() {
		deadline := time.Now().Add(relayIdleTimeout)
		_ = a.SetDeadline(deadline)
		_ = b.SetDeadline(deadline)
	}
	touch()
	stop := context.AfterFunc(ctx, func() {
		_ = a.Close()
		_ = b.Close()
	})
	defer stop()
	aActive := activityConn{Conn: a, touch: touch}
	bActive := activityConn{Conn: b, touch: touch}
	var wg sync.WaitGroup
	copyConn := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, src)
		_ = connio.CloseWrite(dst)
	}
	wg.Add(2)
	go copyConn(bActive, aActive)
	go copyConn(aActive, bActive)
	wg.Wait()
}
