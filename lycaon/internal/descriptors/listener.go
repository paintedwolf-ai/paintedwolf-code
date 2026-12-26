package descriptors

import (
	"context"
	"net"
	"sync"
	"syscall"
)

type listener struct {
	net.Listener
	ctx          context.Context
	cancel       context.CancelFunc
	lease        *Lease
	controller   *Controller
	allowControl bool
}

func (c *Controller) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	return c.listen(ctx, network, address, true)
}

// ListenOrdinary admits tool connections without borrowing the API control slot.
func (c *Controller) ListenOrdinary(ctx context.Context, network, address string) (net.Listener, error) {
	return c.listen(ctx, network, address, false)
}

func (c *Controller) listen(ctx context.Context, network, address string, allowControl bool) (net.Listener, error) {
	standing, ok := c.TryAcquire(Transient, 1)
	if !ok {
		return nil, ErrCapacity
	}
	var config net.ListenConfig
	ln, err := config.Listen(ctx, network, address)
	if err != nil {
		standing.Release()
		c.NoteError(err)
		return nil, err
	}
	attachSocket(standing, ln)
	if !allowControl {
		// Long-lived tool servers may outlive the request that bound the listener.
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithCancel(ctx)
	return &listener{Listener: ln, ctx: ctx, cancel: cancel, lease: standing, controller: c, allowControl: allowControl}, nil
}

func (l *listener) Close() error {
	l.cancel()
	l.lease.BeforeClose()
	err := l.Listener.Close()
	l.lease.Release()
	return err
}

type admittedConn struct {
	net.Conn
	lease *Lease
}

func (c *admittedConn) Close() error {
	c.lease.BeforeClose()
	err := c.Conn.Close()
	c.lease.Release()
	return err
}

// CloseWrite preserves TCP half-close for full-duplex protocol relays. The
// descriptor remains owned until the entire connection closes.
func (c *admittedConn) CloseWrite() error {
	if half, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return half.CloseWrite()
	}
	return nil
}

type controlKey struct{}

func ConnectionContext(ctx context.Context, conn net.Conn) context.Context {
	if c, ok := conn.(*admittedConn); ok && c.lease.class == Control {
		return context.WithValue(ctx, controlKey{}, true)
	}
	return ctx
}
func IsControl(ctx context.Context) bool { v, _ := ctx.Value(controlKey{}).(bool); return v }

func (l *listener) Accept() (net.Conn, error) {
	c := l.controller
	for {
		if l.ctx.Err() != nil {
			return nil, net.ErrClosed
		}
		c.mu.Lock()
		lease, ok := c.tryLocked(Socket, 1)
		if !ok && l.allowControl {
			lease, ok = c.tryLocked(Control, 1)
		}
		if !ok {
			c.waitLocked(l.ctx, sampleInterval)
			c.mu.Unlock()
			continue
		}
		c.mu.Unlock()
		conn, err := l.Listener.Accept()
		if err != nil {
			lease.Release()
			c.NoteError(err)
			return nil, err
		}
		attachSocket(lease, conn)
		return &admittedConn{Conn: conn, lease: lease}, nil
	}
}

// Streams bound long-lived subscriptions independently of TCP connection reuse.
type Streams struct {
	mu    sync.Mutex
	total int
	users map[string]int
}

func (s *Streams) Subscribe(person string) (func(), bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.total >= 64 || s.users[person] >= 8 {
		return nil, false
	}
	if s.users == nil {
		s.users = make(map[string]int)
	}
	s.users[person]++
	s.total++
	return sync.OnceFunc(func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.total--
		s.users[person]--
		if s.users[person] == 0 {
			delete(s.users, person)
		}
	}), true
}

// Dial charges the peak of a dual-stack dial, proxy handshake and socket
// custody. Keeping the envelope until close includes idle transport pools.
func (c *Controller) Dial(next func(context.Context, string, string) (net.Conn, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		lease, ok := c.TryAcquire(Outbound, 4)
		if !ok {
			return nil, ErrCapacity
		}
		conn, err := next(ctx, network, address)
		if err != nil {
			lease.Release()
			c.NoteError(err)
			return nil, err
		}
		attachSocket(lease, conn)
		if unix, ok := conn.(*net.UnixConn); ok {
			return &UnixConn{UnixConn: unix, charge: lease}, nil
		}
		return &admittedConn{Conn: conn, lease: lease}, nil
	}
}

func attachSocket(lease *Lease, socket any) {
	conn, ok := socket.(syscall.Conn)
	if !ok {
		return
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(lease.Attach)
}
