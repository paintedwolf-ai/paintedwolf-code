package nfsserver

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	nfs "github.com/willscott/go-nfs"
)

type scriptedTimeoutErr struct{}

func (scriptedTimeoutErr) Error() string   { return "scripted read timeout" }
func (scriptedTimeoutErr) Timeout() bool   { return true }
func (scriptedTimeoutErr) Temporary() bool { return true }

type scriptedReadStep struct {
	data []byte
	err  error
}

type scriptedRPCConn struct {
	stepCh  chan scriptedReadStep
	cur     []byte
	writeMu sync.Mutex
	outBuf  bytes.Buffer
	replies chan []byte
	closed  chan struct{}
	once    sync.Once
}

func newScriptedRPCConn() *scriptedRPCConn {
	return &scriptedRPCConn{
		stepCh:  make(chan scriptedReadStep),
		replies: make(chan []byte, 8),
		closed:  make(chan struct{}),
	}
}

func (c *scriptedRPCConn) Read(p []byte) (int, error) {
	for {
		if len(c.cur) > 0 {
			n := copy(p, c.cur)
			c.cur = c.cur[n:]
			return n, nil
		}
		select {
		case step := <-c.stepCh:
			if len(step.data) > 0 {
				n := copy(p, step.data)
				if n < len(step.data) {
					c.cur = append([]byte(nil), step.data[n:]...)
				}
				return n, nil
			}
			if step.err != nil {
				return 0, step.err
			}
		case <-c.closed:
			return 0, net.ErrClosed
		}
	}
}

func (c *scriptedRPCConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, _ = c.outBuf.Write(p)
	for c.outBuf.Len() >= 4 {
		raw := c.outBuf.Bytes()
		hdr := binary.BigEndian.Uint32(raw[:4])
		fragLen := int(hdr & 0x7fffffff)
		if c.outBuf.Len() < 4+fragLen {
			break
		}
		frame := append([]byte(nil), raw[4:4+fragLen]...)
		c.outBuf.Next(4 + fragLen)
		c.replies <- frame
	}
	return len(p), nil
}

func (c *scriptedRPCConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *scriptedRPCConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *scriptedRPCConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}
}
func (c *scriptedRPCConn) SetDeadline(time.Time) error      { return nil }
func (c *scriptedRPCConn) SetReadDeadline(time.Time) error  { return nil }
func (c *scriptedRPCConn) SetWriteDeadline(time.Time) error { return nil }

func newLifetimeTestServer(t *testing.T) (*Server, ExportCapability, uint32, uint32) {
	t.Helper()
	tmp := t.TempDir()
	projDir := filepath.Join(tmp, "project")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatalf("mkdir project: %v", err)
	}
	core, err := layeredfs.New(layeredfs.Config{
		ViewID:     "lifetime-view",
		BackingDir: filepath.Join(tmp, "backing"),
		Roots:      []layeredfs.RootSpec{{ID: ProjectRoot, Label: "project", TrunkPath: projDir, IsPrimary: true}},
	})
	if err != nil {
		t.Fatalf("layeredfs.New: %v", err)
	}
	t.Cleanup(func() { _ = core.ReleaseView() })
	uid, gid := uint32(os.Geteuid()), uint32(os.Getegid())
	srv, err := New(core, Config{
		ListenAddr:  "127.0.0.1:0",
		ExpectedUID: uid,
		ExpectedGID: gid,
	})
	if err != nil {
		t.Fatalf("nfsserver.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	capCfg, err := srv.RegisterExport(core.ViewID(), ProjectRoot, "")
	if err != nil {
		t.Fatalf("RegisterExport: %v", err)
	}
	return srv, capCfg, uid, gid
}

func encodeRPCCallFrame(xid, prog, vers, proc, uid, gid uint32, args []byte) []byte {
	var msg bytes.Buffer
	for _, v := range []uint32{xid, 0, rpcVersion2, prog, vers, proc, uint32(nfs.AuthFlavorUnix)} {
		writeUint32(&msg, v)
	}
	var cred bytes.Buffer
	writeUint32(&cred, 1)
	writeString(&cred, "localhost")
	for _, v := range []uint32{uid, gid, 1, gid} {
		writeUint32(&cred, v)
	}
	writeOpaque(&msg, cred.Bytes())
	writeUint32(&msg, 0)
	writeUint32(&msg, 0)
	_, _ = msg.Write(args)

	var frame bytes.Buffer
	writeUint32(&frame, uint32(msg.Len())|0x80000000)
	_, _ = frame.Write(msg.Bytes())
	return frame.Bytes()
}

func encodeMountCallFrame(xid, uid, gid uint32, exportPath string) []byte {
	var args bytes.Buffer
	writeString(&args, exportPath)
	return encodeRPCCallFrame(xid, mountProgramID, mountVersion3, uint32(nfs.MountProcMount), uid, gid, args.Bytes())
}

func encodeGetAttrCallFrame(xid, uid, gid uint32, fh []byte) []byte {
	var args bytes.Buffer
	writeOpaque(&args, fh)
	return encodeRPCCallFrame(xid, nfsProgramID, nfsVersion3, uint32(nfs.NFSProcedureGetAttr), uid, gid, args.Bytes())
}

func parseMountReplyFH(t *testing.T, reply []byte, wantXID uint32) []byte {
	t.Helper()
	r := bytes.NewReader(reply)
	xid, err := readUint32(r)
	if err != nil || xid != wantXID {
		t.Fatalf("mount reply xid=%d err=%v, want %d", xid, err, wantXID)
	}
	for range 3 { // replyType, replyState, verf flavor
		if _, err := readUint32(r); err != nil {
			t.Fatalf("mount reply header: %v", err)
		}
	}
	if _, err := readOpaqueBounded(r, 400); err != nil { // verf body
		t.Fatalf("mount reply verf body: %v", err)
	}
	acceptStat, err := readUint32(r)
	if err != nil || acceptStat != uint32(nfs.ResponseCodeSuccess) {
		t.Fatalf("mount acceptStat=%d err=%v", acceptStat, err)
	}
	mntStat, err := readUint32(r)
	if err != nil || mntStat != uint32(nfs.MountStatusOk) {
		t.Fatalf("mount status=%d err=%v", mntStat, err)
	}
	fh, err := readOpaqueBounded(r, HandleSize)
	if err != nil || len(fh) != HandleSize {
		t.Fatalf("mount root fh len=%d err=%v", len(fh), err)
	}
	return fh
}

func parseNFSReplyStatus(t *testing.T, reply []byte, wantXID uint32) nfs.NFSStatus {
	t.Helper()
	r := bytes.NewReader(reply)
	xid, err := readUint32(r)
	if err != nil || xid != wantXID {
		t.Fatalf("nfs reply xid=%d err=%v, want %d", xid, err, wantXID)
	}
	for range 3 { // replyType, replyState, verf flavor
		if _, err := readUint32(r); err != nil {
			t.Fatalf("nfs reply header: %v", err)
		}
	}
	if _, err := readOpaqueBounded(r, 400); err != nil {
		t.Fatalf("nfs reply verf body: %v", err)
	}
	acceptStat, err := readUint32(r)
	if err != nil || acceptStat != uint32(nfs.ResponseCodeSuccess) {
		t.Fatalf("nfs acceptStat=%d err=%v", acceptStat, err)
	}
	st, err := readUint32(r)
	if err != nil {
		t.Fatalf("nfs status: %v", err)
	}
	return nfs.NFSStatus(st)
}

func startServeConn(srv *Server, conn *scriptedRPCConn) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveConn(srv, conn)
	}()
	return done
}

func pushStep(t *testing.T, conn *scriptedRPCConn, done <-chan struct{}, step scriptedReadStep, label string) {
	t.Helper()
	select {
	case conn.stepCh <- step:
	case <-done:
		t.Fatalf("%s: serveConn terminated before consuming scripted read step", label)
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: timed out waiting for serveConn to read step", label)
	}
}

func requireServeConnTerminates(t *testing.T, done <-chan struct{}, label string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: serveConn did not terminate", label)
	}
}

func requireReply(t *testing.T, conn *scriptedRPCConn, done <-chan struct{}, label string) []byte {
	t.Helper()
	select {
	case reply := <-conn.replies:
		return reply
	case <-done:
		t.Fatalf("%s: serveConn terminated before sending reply", label)
		return nil
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: timed out waiting for reply", label)
		return nil
	}
}

func TestServeConnIdleAndPartialRecordLifetime(t *testing.T) {
	t.Run("first-byte idle timeout on active bound view survives and serves subsequent RPC", func(t *testing.T) {
		srv, capCfg, uid, gid := newLifetimeTestServer(t)
		conn := newScriptedRPCConn()
		done := startServeConn(srv, conn)
		t.Cleanup(func() { _ = conn.Close() })

		pushStep(t, conn, done, scriptedReadStep{data: encodeMountCallFrame(1, uid, gid, capCfg.ExportPath)}, "mount")
		rootFH := parseMountReplyFH(t, requireReply(t, conn, done, "mount"), 1)

		pushStep(t, conn, done, scriptedReadStep{err: scriptedTimeoutErr{}}, "first-byte idle timeout")
		pushStep(t, conn, done, scriptedReadStep{data: encodeGetAttrCallFrame(2, uid, gid, rootFH)}, "post-idle getattr")
		if st := parseNFSReplyStatus(t, requireReply(t, conn, done, "post-idle getattr"), 2); st != nfs.NFSStatusOk {
			t.Fatalf("post-idle GETATTR status = %v, want NFSStatusOk", st)
		}

		pushStep(t, conn, done, scriptedReadStep{err: io.EOF}, "clean EOF")
		requireServeConnTerminates(t, done, "clean EOF after post-idle RPC")
	})

	t.Run("first-byte idle timeout on unbound connection terminates", func(t *testing.T) {
		srv, _, _, _ := newLifetimeTestServer(t)
		conn := newScriptedRPCConn()
		done := startServeConn(srv, conn)
		t.Cleanup(func() { _ = conn.Close() })

		pushStep(t, conn, done, scriptedReadStep{err: scriptedTimeoutErr{}}, "unbound idle timeout")
		requireServeConnTerminates(t, done, "unbound idle timeout")
	})

	t.Run("first-byte idle timeout after view release terminates", func(t *testing.T) {
		srv, capCfg, uid, gid := newLifetimeTestServer(t)
		conn := newScriptedRPCConn()
		done := startServeConn(srv, conn)
		t.Cleanup(func() { _ = conn.Close() })

		pushStep(t, conn, done, scriptedReadStep{data: encodeMountCallFrame(1, uid, gid, capCfg.ExportPath)}, "mount")
		_ = parseMountReplyFH(t, requireReply(t, conn, done, "mount"), 1)

		srv.ReleaseExport(capCfg.ViewID)
		pushStep(t, conn, done, scriptedReadStep{err: scriptedTimeoutErr{}}, "released-view idle timeout")
		requireServeConnTerminates(t, done, "released-view idle timeout")
	})

	t.Run("first-byte idle timeout when server stopped terminates", func(t *testing.T) {
		srv, capCfg, uid, gid := newLifetimeTestServer(t)
		conn := newScriptedRPCConn()
		done := startServeConn(srv, conn)
		t.Cleanup(func() { _ = conn.Close() })

		pushStep(t, conn, done, scriptedReadStep{data: encodeMountCallFrame(1, uid, gid, capCfg.ExportPath)}, "mount")
		_ = parseMountReplyFH(t, requireReply(t, conn, done, "mount"), 1)

		if err := srv.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		pushStep(t, conn, done, scriptedReadStep{err: scriptedTimeoutErr{}}, "stopped-server idle timeout")
		requireServeConnTerminates(t, done, "stopped-server idle timeout")
	})

	partialCases := []struct {
		name  string
		bytes func() []byte
	}{
		{
			name: "timeout after first header byte on active view terminates",
			bytes: func() []byte {
				return []byte{0x80}
			},
		},
		{
			name: "timeout after partial payload on active view terminates",
			bytes: func() []byte {
				var partial bytes.Buffer
				writeUint32(&partial, 16|0x80000000)
				partial.Write([]byte{1, 2, 3, 4})
				return partial.Bytes()
			},
		},
		{
			name: "timeout on continuation fragment header on active view terminates",
			bytes: func() []byte {
				var firstFrag bytes.Buffer
				writeUint32(&firstFrag, 8) // non-last fragment (bit 31 clear)
				firstFrag.Write([]byte{1, 2, 3, 4, 5, 6, 7, 8})
				return firstFrag.Bytes()
			},
		},
		{
			name: "timeout on continuation fragment payload on active view terminates",
			bytes: func() []byte {
				var frags bytes.Buffer
				writeUint32(&frags, 8) // non-last fragment
				frags.Write([]byte{1, 2, 3, 4, 5, 6, 7, 8})
				writeUint32(&frags, 8|0x80000000) // continuation last fragment claiming 8 bytes
				frags.Write([]byte{9, 10})        // only 2 bytes delivered before timeout
				return frags.Bytes()
			},
		},
	}

	for _, tc := range partialCases {
		t.Run(tc.name, func(t *testing.T) {
			srv, capCfg, uid, gid := newLifetimeTestServer(t)
			conn := newScriptedRPCConn()
			done := startServeConn(srv, conn)
			t.Cleanup(func() { _ = conn.Close() })

			pushStep(t, conn, done, scriptedReadStep{data: encodeMountCallFrame(1, uid, gid, capCfg.ExportPath)}, "mount")
			_ = parseMountReplyFH(t, requireReply(t, conn, done, "mount"), 1)

			pushStep(t, conn, done, scriptedReadStep{data: tc.bytes()}, "partial bytes")
			pushStep(t, conn, done, scriptedReadStep{err: scriptedTimeoutErr{}}, "mid-record timeout")
			requireServeConnTerminates(t, done, tc.name)
		})
	}
}
