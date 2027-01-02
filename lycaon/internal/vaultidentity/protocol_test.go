package vaultidentity

import (
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFramesRoundTripAndStayBounded(t *testing.T) {
	var buf bytes.Buffer
	in := Request{Op: OpCreate, Account: "age-x25519-identity-v1:ab", Value: []byte("identity")}
	testutil.FailErr(t, "write frame", WriteFrame(&buf, in))
	var out Request
	testutil.FailErr(t, "read frame", ReadFrame(&buf, &out))
	if out.Op != in.Op || out.Account != in.Account || !bytes.Equal(out.Value, in.Value) {
		t.Fatalf("frame = %+v", out)
	}
	if err := WriteFrame(&buf, Request{Value: make([]byte, maxFrameBytes)}); err == nil {
		t.Fatal("oversized frame accepted")
	}
	if err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 0}), &out); err == nil {
		t.Fatal("empty frame accepted")
	}
	if err := ReadFrame(bytes.NewReader([]byte{0xff, 0xff, 0xff, 0xff}), &out); err == nil {
		t.Fatal("huge frame accepted")
	}
	if err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 2, '{'}), &out); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("truncated frame: %v", err)
	}
	if err := ReadFrame(bytes.NewReader([]byte{0, 0, 0, 1, '{'}), &out); err == nil {
		t.Fatal("malformed JSON accepted")
	}
}

func TestAccountsAreSingleSafePathSegments(t *testing.T) {
	for _, ok := range []string{"age-x25519-identity-v1:0a1b", "a", "A.b_c-d:e", strings.Repeat("a", 128)} {
		if !ValidAccount(ok) {
			t.Fatalf("%q rejected", ok)
		}
	}
	for _, bad := range []string{"", ".hidden", "..", "a/b", "a b", "a\x00", strings.Repeat("a", 129)} {
		if ValidAccount(bad) {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestResponseErrorsCarryStatus(t *testing.T) {
	if err := (Response{Status: StatusOK}).Err(); err != nil {
		t.Fatalf("ok response errored: %v", err)
	}
	err := (Response{Status: StatusRefused, Code: "executable_mismatch", Message: "pw for pid 7"}).Err()
	if err.Error() != "vault identity service: refused (executable_mismatch: pw for pid 7)" {
		t.Fatalf("err = %v", err)
	}
	if (Response{Status: StatusNotFound, Code: "x"}).Err().Error() != "vault identity service: not_found (x)" ||
		(Response{Status: StatusUnavailable}).Err().Error() != "vault identity service: unavailable" {
		t.Fatal("status error wording changed")
	}
}

// shortSocketPath stays under the Unix socket path cap.
func shortSocketPath(t *testing.T, name string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "vi") //nolint:usetesting // Short socket path.
	testutil.FailErr(t, "MkdirTemp", err)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, name)
}

// echoService answers every request with ok and the request's own value,
// closing the connection after `drop` responses when drop is positive.
func echoService(t *testing.T, drop int) string {
	t.Helper()
	path := shortSocketPath(t, "s.sock")
	listener, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen", err)
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				for served := 0; drop <= 0 || served < drop; served++ {
					var req Request
					if ReadFrame(conn, &req) != nil {
						return
					}
					_ = WriteFrame(conn, Response{Status: StatusOK, Value: req.Value, LauncherPID: 7})
				}
			}()
		}
	}()
	return path
}

func TestClientReconnectsAfterTheServiceClosesAnIdleConnection(t *testing.T) {
	client := NewClient(echoService(t, 1))
	defer client.Close()
	for i := range 3 {
		resp, err := client.Do(Request{Op: OpRead, Value: []byte{byte(i)}})
		testutil.FailErr(t, "request", err)
		if resp.LauncherPID != 7 || !bytes.Equal(resp.Value, []byte{byte(i)}) {
			t.Fatalf("response %d = %+v", i, resp)
		}
	}
	testutil.FailErr(t, "close", client.Close())
	testutil.FailErr(t, "close again", client.Close())
}

func TestClientReportsAnAbsentService(t *testing.T) {
	client := NewClient(shortSocketPath(t, "missing.sock"))
	if _, err := client.Do(Request{Op: OpProbe}); !errors.Is(err, ErrServiceAbsent) {
		t.Fatalf("missing socket: %v", err)
	}
	path := shortSocketPath(t, "stale.sock")
	listener, err := net.Listen("unix", path)
	testutil.FailErr(t, "listen", err)
	listener.(*net.UnixListener).SetUnlinkOnClose(false)
	testutil.FailErr(t, "close listener keeping socket file", listener.Close())
	info, err := os.Lstat(path)
	testutil.FailErr(t, "stat leftover socket", err)
	if info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("leftover path %s is not a socket: mode=%v", path, info.Mode())
	}
	if _, err := NewClient(path).Do(Request{Op: OpProbe}); !errors.Is(err, ErrServiceAbsent) {
		t.Fatalf("stale socket: %v", err)
	}
}

// scriptConn scripts one in-memory client connection over net.Pipe without real sockets.
func scriptConn(t *testing.T, handler func(server net.Conn)) net.Conn {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = serverConn.Close() }()
		handler(serverConn)
	}()
	t.Cleanup(func() {
		_ = clientConn.Close()
		<-done
	})
	return clientConn
}

func TestClientRetryAndAttemptCeilingWithFakeTransport(t *testing.T) {
	t.Run("persistent success reuses connection without redial", func(t *testing.T) {
		dials := 0
		c := &Client{
			path: "fake-persist",
			dial: func(string) (net.Conn, error) {
				dials++
				return scriptConn(t, func(srv net.Conn) {
					for range 2 {
						var req Request
						if err := ReadFrame(srv, &req); err != nil {
							return
						}
						_ = WriteFrame(srv, Response{Status: StatusOK, Value: []byte("reply-" + string(req.Op))})
					}
				}), nil
			},
		}
		defer func() { _ = c.Close() }()

		r1, err := c.Do(Request{Op: "first"})
		if err != nil || string(r1.Value) != "reply-first" {
			t.Fatalf("first Do = (%+v, %v)", r1, err)
		}
		r2, err := c.Do(Request{Op: "second"})
		if err != nil || string(r2.Value) != "reply-second" {
			t.Fatalf("second Do = (%+v, %v)", r2, err)
		}
		if dials != 1 {
			t.Fatalf("expected 1 dial across persistent reuse, got %d", dials)
		}
	})

	t.Run("stale connection retries once on replacement and succeeds", func(t *testing.T) {
		dials := 0
		c := &Client{
			path: "fake-stale-ok",
			dial: func(string) (net.Conn, error) {
				dials++
				if dials == 1 {
					return scriptConn(t, func(srv net.Conn) {
						var req Request
						if err := ReadFrame(srv, &req); err != nil {
							return
						}
						_ = WriteFrame(srv, Response{Status: StatusOK, Value: []byte("initial")})
					}), nil
				}
				return scriptConn(t, func(srv net.Conn) {
					var req Request
					if err := ReadFrame(srv, &req); err != nil {
						return
					}
					_ = WriteFrame(srv, Response{Status: StatusOK, Value: []byte("recovered-" + string(req.Op))})
				}), nil
			},
		}
		defer func() { _ = c.Close() }()

		if _, err := c.Do(Request{Op: "prime"}); err != nil {
			t.Fatalf("prime Do failed: %v", err)
		}
		got, err := c.Do(Request{Op: "after-close"})
		if err != nil || string(got.Value) != "recovered-after-close" {
			t.Fatalf("stale recovery Do = (%+v, %v)", got, err)
		}
		if dials != 2 {
			t.Fatalf("expected exactly 1 replacement dial (2 total), got %d", dials)
		}
	})

	t.Run("stale connection replacement failure stops at attempt ceiling", func(t *testing.T) {
		dials := 0
		c := &Client{
			path: "fake-stale-fail",
			dial: func(string) (net.Conn, error) {
				dials++
				if dials == 1 {
					return scriptConn(t, func(srv net.Conn) {
						var req Request
						if err := ReadFrame(srv, &req); err != nil {
							return
						}
						_ = WriteFrame(srv, Response{Status: StatusOK, Value: []byte("primed")})
					}), nil
				}
				return scriptConn(t, func(srv net.Conn) {
					var req Request
					_ = ReadFrame(srv, &req)
				}), nil
			},
		}
		defer func() { _ = c.Close() }()

		if _, err := c.Do(Request{Op: "prime"}); err != nil {
			t.Fatalf("prime Do failed: %v", err)
		}
		if _, err := c.Do(Request{Op: "fail-fresh"}); err == nil {
			t.Fatal("expected error when replacement connection fails")
		}
		if dials != 2 {
			t.Fatalf("expected attempt ceiling of 2 dials, got %d", dials)
		}
	})

	t.Run("delivered refusal response performs zero replacement dials", func(t *testing.T) {
		var framed bytes.Buffer
		if err := WriteFrame(&framed, Response{Status: StatusRefused, Message: "denied"}); err != nil {
			t.Fatalf("frame refusal: %v", err)
		}
		dials := 0
		c := &Client{
			path: "fake-refusal",
			dial: func(string) (net.Conn, error) {
				dials++
				return &scriptedWriteFailConn{readBuf: bytes.NewReader(framed.Bytes()), writeErr: io.ErrClosedPipe}, nil
			},
		}
		defer func() { _ = c.Close() }()

		resp, err := c.Do(Request{Op: "check"})
		if err != nil || resp.Status != StatusRefused || resp.Message != "denied" {
			t.Fatalf("refusal Do = (%+v, %v), want refused response", resp, err)
		}
		if dials != 1 {
			t.Fatalf("expected zero replacement dials after delivered refusal, got %d", dials)
		}
	})

	t.Run("absent service error respects bounded attempt ceiling", func(t *testing.T) {
		dials := 0
		c := &Client{
			path: "fake-absent",
			dial: func(string) (net.Conn, error) {
				dials++
				return nil, ErrServiceAbsent
			},
		}
		if _, err := c.Do(Request{Op: "probe"}); !errors.Is(err, ErrServiceAbsent) {
			t.Fatalf("expected ErrServiceAbsent, got %v", err)
		}
		if dials > 2 {
			t.Fatalf("dial attempts exceeded ceiling: %d", dials)
		}
	})
}

type scriptedWriteFailConn struct {
	readBuf  *bytes.Reader
	writeErr error
}

func (c *scriptedWriteFailConn) Read(p []byte) (int, error)       { return c.readBuf.Read(p) }
func (c *scriptedWriteFailConn) Write([]byte) (int, error)        { return 0, c.writeErr }
func (c *scriptedWriteFailConn) Close() error                     { return nil }
func (c *scriptedWriteFailConn) LocalAddr() net.Addr              { return nil }
func (c *scriptedWriteFailConn) RemoteAddr() net.Addr             { return nil }
func (c *scriptedWriteFailConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptedWriteFailConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptedWriteFailConn) SetWriteDeadline(time.Time) error { return nil }
