//go:build linux

package linuxsandbox

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPathCallFramesRoundTrip(t *testing.T) {
	for _, op := range []string{callOpen, callMkdir, callMknod, callSymlink, callLink, callRename, callUnlink, callTruncate, callListener, callSessionBind, callMetadata} {
		want := pathCall{Op: op, Absolute: 2, Dirs: 2, Mode: 0o644, Umask: 0o22, Flags: 1 << 40,
			Dev: 7, Resolve: 3, Notification: 1<<63 + 5, Caller: 4242, Thread: 4243, Watched: true, Path: "a", NewPath: "b/c", Content: ""}
		raw, err := encodePathCall(want)
		testutil.FailErr(t, "encodePathCall failed", err)
		got, err := decodePathCall(raw)
		testutil.FailErr(t, "decodePathCall failed", err)
		if got != want {
			t.Fatalf("op %s: decoded %+v, want %+v", op, got, want)
		}
	}
}

func TestPathCallFramesRefuseMalformedInput(t *testing.T) {
	if _, err := encodePathCall(pathCall{Op: "chmod"}); err == nil {
		t.Fatal("encoded an unknown op")
	}
	if _, err := encodePathCall(pathCall{Op: callOpen, Dirs: 3}); err == nil {
		t.Fatal("encoded three directories")
	}
	raw, err := encodePathCall(pathCall{Op: callSymlink, Dirs: 1, Notification: 9, Path: "name", Content: "target"})
	testutil.FailErr(t, "encodePathCall failed", err)
	bad := map[string][]byte{
		"short":     raw[:pathCallHeader-1],
		"truncated": raw[:len(raw)-1],
		"trailing":  append(append([]byte{}, raw...), 0),
	}
	for _, mutate := range []struct {
		name string
		at   int
		b    byte
	}{{"op zero", 0, 0}, {"op unknown", 0, byte(len(callOps))}, {"dirs", 2, 3}, {"watched", 3, 2}, {"caller", 51, 0xff}, {"thread", 59, 0xff}} {
		b := append([]byte{}, raw...)
		b[mutate.at] = mutate.b
		bad[mutate.name] = b
	}
	for name, b := range bad {
		if call, err := decodePathCall(b); err == nil || call != (pathCall{}) {
			t.Errorf("%s: decoded a malformed frame as %+v", name, call)
		}
	}
}

// A plan of any length arrives whole, since a packet longer than the reader's
// buffer would be cut without an error.
func TestFloorsArriveWholeAtAnySize(t *testing.T) {
	for _, size := range []int{1, maxPathMessage - 1, maxPathMessage, maxPathMessage + 1, 40 * maxPathMessage} {
		pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("socketpair: %v", err)
		}
		want := bytes.Repeat([]byte("f"), size)
		sent := make(chan error, 1)
		go func() { sent <- sendFloors(pair[0], want) }()
		got, err := receiveFloors(pair[1], make([]byte, maxPathMessage))
		if err != nil {
			t.Fatalf("size %d: receive: %v", size, err)
		}
		if err := <-sent; err != nil {
			t.Fatalf("size %d: send: %v", size, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("size %d: got %d bytes", size, len(got))
		}
		_ = unix.Close(pair[0])
		_ = unix.Close(pair[1])
	}
}

func TestAbandonFailedReleaserDoesNotMarkOtherWaitsReleased(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "ro-fifo")
	testutil.FailErr(t, "mkfifo", unix.Mkfifo(fifo, 0o444))
	testutil.FailErr(t, "chmod", os.Chmod(fifo, 0o444))
	handle := -1
	var dev, ino uint64 = 1, 2
	if os.Geteuid() != 0 {
		fd, err := unix.Open(fifo, unix.O_PATH|unix.O_CLOEXEC, 0)
		testutil.FailErr(t, "open fifo path", err)
		defer func() { _ = unix.Close(fd) }()
		var st unix.Stat_t
		testutil.FailErr(t, "fstat fifo", unix.Fstat(fd, &st))
		handle, dev, ino = fd, st.Dev, st.Ino
	}
	ended1, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	testutil.FailErr(t, "eventfd1", err)
	defer func() { _ = unix.Close(ended1) }()
	ended2, err := unix.Eventfd(0, unix.EFD_NONBLOCK|unix.EFD_CLOEXEC)
	testutil.FailErr(t, "eventfd2", err)
	defer func() { _ = unix.Close(ended2) }()

	w := newFIFOWaits(func(pathCall, pathResult, int) bool { return true })
	wait1 := &fifoWait{
		fifoOpen: &fifoOpen{handle: handle, flags: unix.O_RDONLY, dev: dev, ino: ino},
		call:     pathCall{Thread: 1},
		opened:   -1,
		releaser: -1,
		ended:    ended1,
	}
	wait2 := &fifoWait{
		fifoOpen: &fifoOpen{handle: handle, flags: unix.O_RDONLY, dev: dev, ino: ino},
		call:     pathCall{Thread: 2},
		opened:   -1,
		releaser: -1,
		ended:    ended2,
	}
	w.threads[1] = wait1
	w.threads[2] = wait2

	w.mu.Lock()
	w.abandon(wait1)
	w.mu.Unlock()

	if wait2.released {
		t.Fatal("other wait was marked released after releaser open failed")
	}
	if len(w.releasing) != 0 {
		t.Fatalf("releasing map has %d entries after releaser open failed, want 0", len(w.releasing))
	}
}
