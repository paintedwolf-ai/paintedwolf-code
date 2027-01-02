//go:build linux

package linuxsandbox

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// fakeKernel stands in for the seccomp listener. A call is pending until it is
// answered or its caller ends; descriptors are real.
type fakeKernel struct {
	mu        sync.Mutex
	over      map[uint64]bool
	held      map[uint64]bool
	installed map[uint64]int
	// endsWhenHeld makes a caller end just before it can be held.
	endsWhenHeld bool
	answers      chan kernelAnswer
}

// kernelAnswer is what one caller sees: its result and the descriptor it got,
// or -1, and whether it was held before.
type kernelAnswer struct {
	seccompNotifResp
	fd   int
	held bool
}

func (k *fakeKernel) ioctl(_ int, request uint, arg unsafe.Pointer) (uintptr, unix.Errno) {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch request {
	case unix.SECCOMP_IOCTL_NOTIF_ID_VALID:
		if k.over[*(*uint64)(arg)] {
			return 0, unix.ENOENT
		}
		return 0, 0
	case unix.SECCOMP_IOCTL_NOTIF_ADDFD:
		add := *(*seccompNotifAddfd)(arg)
		if add.Flags&unix.SECCOMP_ADDFD_FLAG_SETFD != 0 && add.NewFD == beyondDescriptors {
			k.held[add.ID], k.over[add.ID] = true, k.over[add.ID] || k.endsWhenHeld
			return 0, unix.EBADF
		}
		if k.over[add.ID] {
			return 0, unix.ENOENT
		}
		fd, err := unix.FcntlInt(uintptr(add.SrcFD), unix.F_DUPFD_CLOEXEC, 0)
		if err != nil {
			return 0, errnoOf(err, unix.EBADF)
		}
		k.installed[add.ID] = fd
		return uintptr(fd), 0
	case unix.SECCOMP_IOCTL_NOTIF_SEND:
		answer := kernelAnswer{seccompNotifResp: *(*seccompNotifResp)(arg), fd: -1}
		if k.over[answer.ID] {
			return 0, unix.ENOENT
		}
		k.over[answer.ID] = true
		if fd, ok := k.installed[answer.ID]; ok {
			answer.fd = fd
		}
		answer.held = k.held[answer.ID]
		k.answers <- answer
		return 0, 0
	}
	return 0, unix.EINVAL
}

func (k *fakeKernel) endCaller(id uint64) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.over[id] = true
}

// startPerformerOnFakeKernel lends a performer that may write below root the
// fake kernel's listener.
func startPerformerOnFakeKernel(t *testing.T, root string) (*fakeKernel, *performerClient) {
	t.Helper()
	kernel := &fakeKernel{over: map[uint64]bool{}, held: map[uint64]bool{}, installed: map[uint64]int{}, answers: make(chan kernelAnswer, 8)}
	original := seccompIoctl
	listener, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	testutil.FailErr(t, "listener fixture", err)
	t.Cleanup(func() {
		seccompIoctl = original
		_ = unix.Close(listener)
		for _, fd := range kernel.installed {
			_ = unix.Close(fd)
		}
	})
	seccompIoctl = kernel.ioctl
	client := startTestPerformer(t, Filesystem{WriteRoots: []string{root}})
	testutil.FailErr(t, "lend listener", client.lend(listener, func(pathResult) {}))
	return kernel, client
}

func makePipe(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(root, "pipe")
	testutil.FailErr(t, "make a named pipe", unix.Mkfifo(path, 0o600))
	return path
}

func openRaw(t *testing.T, path string, flags int) int {
	t.Helper()
	fd, err := unix.Open(path, flags|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "open "+path, err)
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

// requireStillWaiting performs another call and requires its answer to be the
// next one, so every earlier open waits and the performer serves on.
func requireStillWaiting(t *testing.T, kernel *fakeKernel, client *performerClient, root string, id uint64) {
	t.Helper()
	made := filepath.Join(root, "made-"+strconv.FormatUint(id, 10))
	testutil.FailErr(t, "forward another call", client.forward(pathCall{Op: callMkdir, Path: made, Absolute: 1, Mode: 0o700, Notification: id}, nil))
	if got := testutil.Receive(t, "another call is answered while an open waits", kernel.answers); got.ID != id || got.Error != 0 {
		t.Fatalf("answer %+v, want call %d performed and the open still waiting", got, id)
	}
}

// requireReaderGone requires that the performer dropped the read end it held.
func requireReaderGone(t *testing.T, client *performerClient, pipe string) {
	t.Helper()
	testutil.WaitFor(t, "every forwarded call is acknowledged", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return len(client.pending) == 0
	})
	fd, err := unix.Open(pipe, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err == nil {
		_ = unix.Close(fd)
	}
	if !errors.Is(err, unix.ENXIO) {
		t.Fatalf("a writer after the wait ended: %v, want ENXIO as nobody reads the pipe", err)
	}
}

func requireNonblocking(t *testing.T, fd int, want bool) {
	t.Helper()
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFL, 0)
	testutil.FailErr(t, "read descriptor flags", err)
	if got := flags&unix.O_NONBLOCK != 0; got != want {
		t.Fatalf("nonblocking = %v, want %v as the caller asked", got, want)
	}
}

func requireCarries(t *testing.T, writer, reader int) {
	t.Helper()
	_, err := unix.Write(writer, []byte("through"))
	testutil.FailErr(t, "write to the pipe", err)
	buf := make([]byte, 16)
	n, err := unix.Read(reader, buf)
	testutil.FailErr(t, "read from the pipe", err)
	if string(buf[:n]) != "through" {
		t.Fatalf("read %q from the pipe", buf[:n])
	}
}

func TestReaderWaitsForAWriterWithoutHoldingUpOtherCalls(t *testing.T) {
	root := t.TempDir()
	kernel, client := startPerformerOnFakeKernel(t, root)
	pipe := makePipe(t, root)
	testutil.FailErr(t, "forward the reader's open", client.forward(pathCall{Op: callOpen, Path: pipe, Absolute: 1, Notification: 1}, nil))
	requireStillWaiting(t, kernel, client, root, 2)

	// A nonblocking writer opens only where the kernel counts a reader.
	writer := openRaw(t, pipe, unix.O_WRONLY|unix.O_NONBLOCK)
	got := testutil.Receive(t, "the reader's open ends", kernel.answers)
	if got.ID != 1 || got.Error != 0 || got.fd < 0 || got.Val != int64(got.fd) {
		t.Fatalf("answer %+v, want the opened read end", got)
	}
	requireNonblocking(t, got.fd, false)
	requireCarries(t, writer, got.fd)
}

// The open was decided on one pipe; another file at its name since then is not
// opened, and not truncated.
func TestWaitingWriterOpensThePipeItWasDecidedOn(t *testing.T) {
	root := t.TempDir()
	kernel, client := startPerformerOnFakeKernel(t, root)
	pipe := makePipe(t, root)
	testutil.FailErr(t, "forward the writer's open", client.forward(pathCall{
		Op: callOpen, Path: pipe, Absolute: 1, Flags: unix.O_WRONLY | unix.O_CREAT | unix.O_TRUNC, Mode: 0o600, Notification: 1,
	}, nil))
	requireStillWaiting(t, kernel, client, root, 2)
	moved := filepath.Join(root, "moved")
	testutil.FailErr(t, "move the pipe", os.Rename(pipe, moved))
	testutil.FailErr(t, "put a file at its name", os.WriteFile(pipe, []byte("kept"), 0o600))
	requireStillWaiting(t, kernel, client, root, 3)

	reader := openRaw(t, moved, unix.O_RDONLY|unix.O_NONBLOCK)
	got := testutil.Receive(t, "the writer's open ends", kernel.answers)
	if got.ID != 1 || got.Error != 0 || got.fd < 0 {
		t.Fatalf("answer %+v, want the opened write end", got)
	}
	requireNonblocking(t, got.fd, false)
	requireCarries(t, got.fd, reader)
	content, err := os.ReadFile(pipe)
	testutil.FailErr(t, "read the file at the old name", err)
	if string(content) != "kept" {
		t.Fatalf("the file at the old name holds %q", content)
	}
}

func TestSignalEndsACallersWaitForAPipe(t *testing.T) {
	root := t.TempDir()
	kernel, client := startPerformerOnFakeKernel(t, root)
	pipe := makePipe(t, root)
	// A stopped process keeps a signal pending, as a caller waiting in the
	// kernel does.
	caller := exec.Command("sleep", "3600")
	testutil.FailErr(t, "start the caller", caller.Start())
	t.Cleanup(func() { _ = caller.Process.Kill(); _ = caller.Wait() })
	pid := caller.Process.Pid
	testutil.FailErr(t, "stop the caller", unix.Kill(pid, unix.SIGSTOP))
	testutil.WaitFor(t, "the caller is stopped", func() bool {
		status, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
		testutil.FailErr(t, "read the caller's status", err)
		return bytes.Contains(status, []byte("\nState:\tT"))
	})
	testutil.FailErr(t, "forward the reader's open", client.forward(pathCall{Op: callOpen, Path: pipe, Absolute: 1, Notification: 1, Thread: pid}, nil))
	requireStillWaiting(t, kernel, client, root, 2)

	testutil.FailErr(t, "signal the caller", unix.Kill(pid, unix.SIGTERM))
	got := testutil.Receive(t, "the signal ends the open", kernel.answers)
	if got.ID != 1 || got.Error != -int32(errRestart) || got.fd >= 0 {
		t.Fatalf("answer %+v, want a restart and no descriptor", got)
	}
	requireReaderGone(t, client, pipe)
}

func TestCallerThatEndsLeavesNoReaderOnThePipe(t *testing.T) {
	root := t.TempDir()
	kernel, client := startPerformerOnFakeKernel(t, root)
	pipe := makePipe(t, root)
	testutil.FailErr(t, "forward the reader's open", client.forward(pathCall{Op: callOpen, Path: pipe, Absolute: 1, Notification: 1}, nil))
	requireStillWaiting(t, kernel, client, root, 2)
	kernel.endCaller(1)
	requireReaderGone(t, client, pipe)
	requireStillWaiting(t, kernel, client, root, 3)
}

func TestPipeOpenIsRefusedWhereNothingTellsThatItsCallerEnded(t *testing.T) {
	root := t.TempDir()
	client := startTestPerformer(t, Filesystem{WriteRoots: []string{root}})
	pipe := makePipe(t, root)
	result, opened, err := client.call(pathCall{Op: callOpen, Path: pipe, Absolute: 1}, nil)
	testutil.FailErr(t, "open without a listener", err)
	if unix.Errno(result.Errno) != unix.ENXIO || opened >= 0 {
		t.Fatalf("result %+v with descriptor %d, want ENXIO alone", result, opened)
	}
	requireReaderGone(t, client, pipe)
}

// A blocking open ends for a writer that has gone again, so a reader sees its
// data or the end of the pipe, and for one that has written nothing yet.
func TestEveryWriterEndsAReadersWait(t *testing.T) {
	for _, c := range []struct {
		name, data string
		leaves     bool
	}{{"stays silent", "", false}, {"writes and leaves", "data", true}, {"leaves silent", "", true}} {
		t.Run(c.name, func(t *testing.T) {
			pipe := makePipe(t, t.TempDir())
			fd, waiting, err := openOrWait(unix.AT_FDCWD, pipe, unix.OpenHow{Flags: unix.O_RDONLY | unix.O_CLOEXEC})
			testutil.FailErr(t, "open the read end", err)
			if fd >= 0 || waiting == nil {
				t.Fatalf("open without a writer: descriptor %d, waiting %+v", fd, waiting)
			}
			defer waiting.close()
			if fd, err := waiting.try(); !errors.Is(err, errPipeWaits) {
				t.Fatalf("try without a writer: descriptor %d, %v", fd, err)
			}
			writer, err := unix.Open(pipe, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
			testutil.FailErr(t, "open the write end", err)
			_, err = unix.Write(writer, []byte(c.data))
			testutil.FailErr(t, "write", err)
			if c.leaves {
				testutil.FailErr(t, "close the write end", unix.Close(writer))
			} else {
				defer func() { _ = unix.Close(writer) }()
			}
			reader, err := waiting.try()
			testutil.FailErr(t, "try with a writer", err)
			defer func() { _ = unix.Close(reader) }()
			requireNonblocking(t, reader, false)
			if !c.leaves {
				return
			}
			buf := make([]byte, 16)
			n, err := unix.Read(reader, buf)
			testutil.FailErr(t, "read", err)
			if string(buf[:n]) != c.data {
				t.Fatalf("read %q, want %q", buf[:n], c.data)
			}
		})
	}
}

func TestPipeOpensThatNeedNoOtherEndDoNotWait(t *testing.T) {
	for _, c := range []struct {
		name        string
		flags       uint64
		reader      bool
		nonblocking bool
	}{
		{"nonblocking reader", unix.O_RDONLY | unix.O_NONBLOCK, false, true},
		{"both ends", unix.O_RDWR, false, false},
		{"path handle", unix.O_PATH, false, false},
		{"writer with a reader there", unix.O_WRONLY, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			pipe := makePipe(t, t.TempDir())
			if c.reader {
				openRaw(t, pipe, unix.O_RDONLY|unix.O_NONBLOCK)
			}
			fd, waiting, err := openOrWait(unix.AT_FDCWD, pipe, unix.OpenHow{Flags: c.flags | unix.O_CLOEXEC})
			testutil.FailErr(t, "open", err)
			if waiting != nil || fd < 0 {
				t.Fatalf("descriptor %d, waiting %+v, want it open at once", fd, waiting)
			}
			defer func() { _ = unix.Close(fd) }()
			requireNonblocking(t, fd, c.nonblocking)
		})
	}
}

// A name is changed only once its caller can no longer leave the call and make
// it again, and not at all for a caller that ended by then.
func TestNameChangeWaitsUntilItsCallerIsHeld(t *testing.T) {
	restarts := restartsAnsweredCalls
	restartsAnsweredCalls = func() bool { return true }
	t.Cleanup(func() { restartsAnsweredCalls = restarts })
	for _, ends := range []bool{false, true} {
		t.Run("caller ends "+strconv.FormatBool(ends), func(t *testing.T) {
			root := t.TempDir()
			kernel, client := startPerformerOnFakeKernel(t, root)
			kernel.endsWhenHeld = ends
			made := filepath.Join(root, "made")
			raw := append([]byte(made), 0)
			var pin runtime.Pinner
			pin.Pin(&raw[0])
			defer pin.Unpin()
			call := seccompNotif{ID: 1, PID: uint32(os.Getpid()), Nr: unix.SYS_MKDIRAT}
			call.Args[1], call.Args[2] = uint64(uintptr(unsafe.Pointer(&raw[0]))), 0o700
			s := &supervisor{performer: client, targets: newTargetHandles()}
			_, errno, examined := s.perform(0, call)
			if !examined {
				t.Fatal("the call counted as unexamined")
			}
			if ends {
				if errno != unix.EINTR {
					t.Fatalf("errno %v, want EINTR", errno)
				}
				// The performer serves in order, so it has nothing left to make.
				requireStillWaiting(t, kernel, client, root, 2)
				if _, err := os.Lstat(made); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("a call whose caller ended was performed: %v", err)
				}
				return
			}
			if errno != errAnswered {
				t.Fatalf("errno %v, want the performer to answer", errno)
			}
			if got := testutil.Receive(t, "the name change is answered", kernel.answers); got.ID != 1 || got.Error != 0 || !got.held {
				t.Fatalf("answer %+v, want success for a caller that was held", got)
			}
			if info, err := os.Lstat(made); err != nil || !info.IsDir() {
				t.Fatalf("the directory was not made: %v", err)
			}
		})
	}
}
