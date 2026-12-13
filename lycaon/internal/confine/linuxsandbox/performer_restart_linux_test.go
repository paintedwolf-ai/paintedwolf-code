//go:build linux

package linuxsandbox

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// TestInterruptedUnlinkRestartSucceedsWithoutWeakeningFloors verifies that when
// a caller's unlinkat succeeds in the performer and SECCOMP_IOCTL_NOTIF_SEND
// returns ENOENT (signal interruption such as Go's SIGURG), the kernel's
// restarted unlinkat from the same thread succeeds instead of returning ENOENT,
// while other threads, subsequent calls, and floor refusals keep exact semantics.
func TestInterruptedUnlinkRestartSucceedsWithoutWeakeningFloors(t *testing.T) {
	root := t.TempDir()
	probe := filepath.Join(root, ".pw-confinement-probe")
	testutil.FailErr(t, "seed probe", os.WriteFile(probe, []byte{0}, 0o600))
	policyFile := filepath.Join(root, "AGENTS.md")
	testutil.FailErr(t, "seed policy", os.WriteFile(policyFile, []byte("keep"), 0o600))

	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	testutil.FailErr(t, "performer socketpair", err)
	listener, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	testutil.FailErr(t, "listener eventfd", err)
	defer func() {
		_ = unix.Close(pair[0])
		_ = unix.Close(listener)
	}()

	orig := seccompIoctl
	t.Cleanup(func() { seccompIoctl = orig })

	var mu sync.Mutex
	var answered []seccompNotifResp
	interruptIDs := map[uint64]bool{1: true}
	seccompIoctl = func(_ int, req uint, arg unsafe.Pointer) (uintptr, unix.Errno) {
		if req != unix.SECCOMP_IOCTL_NOTIF_SEND {
			return 0, unix.EINVAL
		}
		resp := *(*seccompNotifResp)(arg)
		mu.Lock()
		defer mu.Unlock()
		if interruptIDs[resp.ID] {
			return 0, unix.ENOENT
		}
		answered = append(answered, resp)
		return 0, 0
	}

	floors, err := json.Marshal(Filesystem{
		WriteRoots:    []string{root},
		ReadOnlyNames: []NamedFloor{{Below: root, Name: "AGENTS.md"}},
	})
	testutil.FailErr(t, "marshal floors", err)
	testutil.FailErr(t, "send floors", sendFloors(pair[0], floors))

	done := make(chan error, 1)
	go func() {
		defer func() { _ = unix.Close(pair[1]) }()
		done <- servePathCalls(pair[1])
	}()

	send := func(call pathCall, fds []int) pathResult {
		t.Helper()
		raw, err := encodePathCall(call)
		testutil.FailErr(t, "encode call", err)
		var rights []byte
		if len(fds) > 0 {
			rights = unix.UnixRights(fds...)
		}
		testutil.FailErr(t, "send call", unix.Sendmsg(pair[0], raw, rights, nil, 0))
		if call.Op == callListener {
			return pathResult{}
		}
		buf := make([]byte, maxPathMessage)
		n, _, _, _, err := unix.Recvmsg(pair[0], buf, nil, unix.MSG_CMSG_CLOEXEC)
		testutil.FailErr(t, "recv reply", err)
		var res pathResult
		testutil.FailErr(t, "decode reply", json.Unmarshal(buf[:n], &res))
		return res
	}

	send(pathCall{Op: callListener, Dirs: 1}, []int{listener})

	// 1. Thread 101 unlinks probe; performer removes it, but NOTIF_SEND returns
	// ENOENT (caller interrupted by SIGURG).
	res1 := send(pathCall{
		Op: callUnlink, Path: probe, Absolute: 1,
		Notification: 1, Caller: 100, Thread: 101,
	}, nil)
	if res1.Errno != 0 {
		t.Fatalf("initial unlink errno = %d, want 0", res1.Errno)
	}
	if _, err := os.Lstat(probe); !os.IsNotExist(err) {
		t.Fatalf("probe should be removed after initial unlink, err = %v", err)
	}

	// 2. A different thread (102) unlinking the same missing path must still get ENOENT.
	resOther := send(pathCall{
		Op: callUnlink, Path: probe, Absolute: 1,
		Notification: 2, Caller: 100, Thread: 102,
	}, nil)
	if resOther.Errno != int(unix.ENOENT) {
		t.Fatalf("other thread unlink errno = %d, want ENOENT", resOther.Errno)
	}

	// 3. Thread 101 restarts the interrupted unlinkat -> must succeed (errno 0).
	resRestart := send(pathCall{
		Op: callUnlink, Path: probe, Absolute: 1,
		Notification: 3, Caller: 100, Thread: 101,
	}, nil)
	if resRestart.Errno != 0 {
		t.Fatalf("restarted unlink errno = %d, want 0", resRestart.Errno)
	}

	// 4. A subsequent unlink by thread 101 after consumption must get ENOENT.
	resAgain := send(pathCall{
		Op: callUnlink, Path: probe, Absolute: 1,
		Notification: 4, Caller: 100, Thread: 101,
	}, nil)
	if resAgain.Errno != int(unix.ENOENT) {
		t.Fatalf("post-restart unlink errno = %d, want ENOENT", resAgain.Errno)
	}

	// 5. Floor-refused unlink is never turned into success.
	resFloor := send(pathCall{
		Op: callUnlink, Path: policyFile, Absolute: 1,
		Notification: 5, Caller: 100, Thread: 101,
	}, nil)
	if resFloor.Refusal == nil || resFloor.Errno == 0 {
		t.Fatalf("policy floor unlink = %+v, want refusal", resFloor)
	}

	// 6. Interrupted relative unlink matches dirfd (dev, ino) and rejects a different dir.
	subA := filepath.Join(root, "a")
	subB := filepath.Join(root, "b")
	testutil.FailErr(t, "mkdir a", os.Mkdir(subA, 0o700))
	testutil.FailErr(t, "mkdir b", os.Mkdir(subB, 0o700))
	testutil.FailErr(t, "seed a/rel", os.WriteFile(filepath.Join(subA, "rel"), []byte("x"), 0o600))
	fdA, err := unix.Open(subA, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "open subA", err)
	defer func() { _ = unix.Close(fdA) }()
	fdB, err := unix.Open(subB, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "open subB", err)
	defer func() { _ = unix.Close(fdB) }()

	mu.Lock()
	interruptIDs[6] = true
	mu.Unlock()
	resRel1 := send(pathCall{
		Op: callUnlink, Path: "rel", Dirs: 1,
		Notification: 6, Caller: 100, Thread: 103,
	}, []int{fdA})
	if resRel1.Errno != 0 {
		t.Fatalf("initial relative unlink errno = %d, want 0", resRel1.Errno)
	}
	resRelWrongDir := send(pathCall{
		Op: callUnlink, Path: "rel", Dirs: 1,
		Notification: 7, Caller: 100, Thread: 103,
	}, []int{fdB})
	if resRelWrongDir.Errno != int(unix.ENOENT) {
		t.Fatalf("wrong-dir relative unlink errno = %d, want ENOENT", resRelWrongDir.Errno)
	}

	// Verify kernel responses recorded for completed notifications 2, 3, 4, 7.
	mu.Lock()
	got := append([]seccompNotifResp(nil), answered...)
	mu.Unlock()
	wantByID := map[uint64]int32{
		2: -int32(unix.ENOENT),
		3: 0,
		4: -int32(unix.ENOENT),
		7: -int32(unix.ENOENT),
	}
	for _, r := range got {
		want, ok := wantByID[r.ID]
		if !ok {
			t.Fatalf("unexpected answered notification %+v", r)
		}
		if r.Error != want {
			t.Fatalf("notification %d answered error=%d, want %d", r.ID, r.Error, want)
		}
		delete(wantByID, r.ID)
	}
	if len(wantByID) != 0 {
		t.Fatalf("missing kernel answers for notifications %v", wantByID)
	}

	_ = unix.Shutdown(pair[0], unix.SHUT_RDWR)
	testutil.FailErr(t, "servePathCalls exit", <-done)
}
