package descriptors

import (
	"context"
	"net"
)

// UnixListener retains the native socket operations used for peer verification
// and descriptor passing. Accepted peers have ordinary connection capacity.
type UnixListener struct {
	*net.UnixListener
	charge *Lease
	ctx    context.Context
	stop   context.CancelFunc
}

func ListenUnix(open func() (*net.UnixListener, error)) (*UnixListener, error) {
	c := Process()
	charge, ok := c.TryAcquire(Transient, 1)
	if !ok {
		return nil, ErrCapacity
	}
	raw, err := open()
	if err != nil {
		charge.Release()
		c.NoteError(err)
		return nil, err
	}
	attachSocket(charge, raw)
	ctx, stop := context.WithCancel(context.Background())
	return &UnixListener{raw, charge, ctx, stop}, nil
}
func (l *UnixListener) Close() error {
	l.stop()
	l.charge.BeforeClose()
	err := l.UnixListener.Close()
	l.charge.Release()
	return err
}

type UnixConn struct {
	*net.UnixConn
	charge *Lease
}

func (c *UnixConn) Close() error {
	c.charge.BeforeClose()
	err := c.UnixConn.Close()
	c.charge.Release()
	return err
}
func (l *UnixListener) AcceptUnix() (*UnixConn, error) {
	c := Process()
	charge, err := c.Acquire(l.ctx, Socket, 1)
	if err != nil {
		return nil, err
	}
	raw, err := l.UnixListener.AcceptUnix()
	if err != nil {
		charge.Release()
		c.NoteError(err)
		return nil, err
	}
	attachSocket(charge, raw)
	return &UnixConn{raw, charge}, nil
}

// NativeUnix supplies syscall access while the caller retains and closes the
// original admitted connection.
func NativeUnix(conn net.Conn) (*net.UnixConn, bool) {
	if owned, ok := conn.(*admittedConn); ok {
		conn = owned.Conn
	}
	raw, ok := conn.(*net.UnixConn)
	return raw, ok
}

func (l *UnixListener) Accept() (net.Conn, error) {
	c, err := l.AcceptUnix()
	if err != nil {
		return nil, err
	}
	return c, nil
}
