package outboundhttp

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A body the transport has read but not written is still in host custody:
// only a connection write after the read dispatches it, once.
func TestBodyDispatchesOnlyWhenAWriteCarriesIt(t *testing.T) {
	var headers, body int
	obs := &dispatchObserver{onHeaders: func() { headers++ }, onBody: func() { body++ }}
	obs.gotConn()
	obs.wrote()
	obs.bodyRead()
	if headers != 1 || body != 0 {
		t.Fatalf("after a buffered read: headers=%d body=%d, want 1 and 0", headers, body)
	}
	obs.wrote()
	obs.bodyRead()
	obs.wrote()
	if headers != 1 || body != 1 {
		t.Fatalf("after writes: headers=%d body=%d, want 1 and 1", headers, body)
	}

	unsent := &dispatchObserver{onBody: func() { t.Fatal("a body whose write never happened was dispatched") }}
	unsent.gotConn()
	unsent.bodyRead()
}

// recordingConn notes whether the hand-off was recorded when each write began.
type recordingConn struct {
	net.Conn
	recorded *bool
	seen     []bool
}

func (c *recordingConn) Write(p []byte) (int, error) {
	c.seen = append(c.seen, *c.recorded)
	return len(p), nil
}

// The hand-off is recorded before the bytes leave, so a response that settles
// the request while a write is still returning cannot leave a value that may
// have reached the server recorded as undispatched.
func TestHandOffIsRecordedBeforeTheWrite(t *testing.T) {
	recorded := false
	obs := &dispatchObserver{onHeaders: func() { recorded = true }}
	obs.gotConn()
	conn := &recordingConn{recorded: &recorded}
	wrapped := &dispatchConn{Conn: conn, obs: obs}
	if _, err := wrapped.Write(nil); err != nil || recorded {
		t.Fatalf("an empty write recorded a hand-off: err=%v", err)
	}
	if _, err := wrapped.Write([]byte("GET / HTTP/1.1\r\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if len(conn.seen) != 2 || conn.seen[0] || !conn.seen[1] {
		t.Fatalf("hand-off recorded at each write = %v, want [false true]", conn.seen)
	}
}

type barrierWriteConn struct {
	net.Conn
	firstStarted  chan struct{}
	releaseFirst  chan struct{}
	finishClosing chan struct{}
	firstOnce     sync.Once
	closeOnce     sync.Once
	mu            sync.Mutex
	written       bytes.Buffer
}

func (c *barrierWriteConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		c.firstOnce.Do(func() { close(c.firstStarted) })
		<-c.releaseFirst
		return 0, nil
	}
	c.mu.Lock()
	c.written.Write(p)
	c.mu.Unlock()
	return len(p), nil
}

func (c *barrierWriteConn) Close() error {
	c.closeOnce.Do(func() { close(c.finishClosing) })
	return nil
}

// A write that begins while finish is waiting or after finish returns must
// send nothing, report nothing, and return net.ErrClosed.
func TestWriteAfterFinishSendsNothingAndReturnsClosed(t *testing.T) {
	var headers atomic.Int32
	obs := &dispatchObserver{onHeaders: func() { headers.Add(1) }}
	obs.gotConn()
	conn := &barrierWriteConn{
		firstStarted:  make(chan struct{}),
		releaseFirst:  make(chan struct{}),
		finishClosing: make(chan struct{}),
	}
	obs.conns = append(obs.conns, conn)
	wrapped := &dispatchConn{Conn: conn, obs: obs}

	firstDone := make(chan error, 1)
	go func() {
		_, err := wrapped.Write(nil)
		firstDone <- err
	}()
	<-conn.firstStarted

	finishDone := make(chan struct{})
	go func() {
		obs.finish()
		close(finishDone)
	}()
	<-conn.finishClosing

	// Second write begins after finish started and while finish waits for first.
	n, err := wrapped.Write([]byte("late-bytes"))
	if n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write while finish waits = (%d, %v), want (0, net.ErrClosed)", n, err)
	}
	close(conn.releaseFirst)
	testutil.FailErr(t, "first write", <-firstDone)
	<-finishDone

	if got := headers.Load(); got != 0 {
		t.Fatalf("headers callback count = %d, want 0", got)
	}
	conn.mu.Lock()
	gotBytes := conn.written.String()
	conn.mu.Unlock()
	if gotBytes != "" {
		t.Fatalf("underlying conn received %q, want empty", gotBytes)
	}

	// A write after finish has returned must also send nothing, report nothing, and return net.ErrClosed.
	n, err = wrapped.Write([]byte("-after"))
	if n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatalf("write after finish = (%d, %v), want (0, net.ErrClosed)", n, err)
	}
	if got := headers.Load(); got != 0 {
		t.Fatalf("headers callback count after finish = %d, want 0", got)
	}
	conn.mu.Lock()
	gotBytes = conn.written.String()
	conn.mu.Unlock()
	if gotBytes != "" {
		t.Fatalf("underlying conn received %q after finish, want empty", gotBytes)
	}
}

// A connection whose dial completes after finish must be closed immediately
// and never handed to the transport.
func TestDialCompletingAfterFinishClosesConnectionAndReturnsClosed(t *testing.T) {
	dialStarted := make(chan struct{})
	releaseDial := make(chan struct{})
	dialed := &barrierWriteConn{
		finishClosing: make(chan struct{}),
	}
	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			close(dialStarted)
			<-releaseDial
			return dialed, nil
		},
	}
	obs := observeDispatch(transport, nil, nil)

	type dialResult struct {
		conn net.Conn
		err  error
	}
	done := make(chan dialResult, 1)
	go func() {
		conn, err := transport.DialContext(t.Context(), "tcp", "example.com:443")
		done <- dialResult{conn: conn, err: err}
	}()
	<-dialStarted

	obs.finish()
	close(releaseDial)

	res := <-done
	if res.conn != nil || !errors.Is(res.err, net.ErrClosed) {
		t.Fatalf("late dial = (%v, %v), want (nil, net.ErrClosed)", res.conn, res.err)
	}
	select {
	case <-dialed.finishClosing:
	default:
		t.Fatal("late dialed connection was not closed immediately")
	}
}
