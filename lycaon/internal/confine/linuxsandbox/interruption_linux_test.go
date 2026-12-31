//go:build linux

package linuxsandbox

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// ERESTARTSYS reaches the program itself when the kernel did not choose the
// calling thread for the signal, so it answers only where that is certain, and
// another thread gets the time to handle a signal to the process.
func TestInterruptionRestartsOnlyTheThreadThatHandlesTheSignal(t *testing.T) {
	const none, term = "0000000000000000", "0000000000004000"
	for _, c := range []struct {
		name, threads, own, shared, blocked string
		first, later                        unix.Errno
	}{
		{"no signal", "1", none, none, none, 0, 0},
		{"signal to the thread", "4", term, none, none, errRestart, errRestart},
		{"signal to a process of one thread", "1", none, term, none, errRestart, errRestart},
		{"signal to a process of several threads", "4", none, term, none, 0, unix.EINTR},
		{"blocked signals", "1", term, term, term, 0, 0},
	} {
		status := []byte("Name:\tprobe\nThreads:\t" + c.threads + "\nSigPnd:\t" + c.own + "\nShdPnd:\t" + c.shared + "\nSigBlk:\t" + c.blocked + "\n")
		var waiting interruption
		start := time.Unix(1, 0)
		first, later := waiting.of(status, start), waiting.of(status, start.Add(interruptionCheck))
		if first != c.first || later != c.later {
			t.Errorf("%s: %v then %v, want %v then %v", c.name, first, later, c.first, c.later)
		}
	}
}

func TestOnlyKernelsKnownToKeepAnswersSkipTheHold(t *testing.T) {
	for release, want := range map[string]bool{
		"6.2.0-39-generic": true, "6.17.3": true, "6.18.0-rc1": false, "6.18": false, "7.0.0-1020-azure": false, "unknown": true,
	} {
		if got := olderThan618(release); got != want {
			t.Errorf("olderThan618(%q) = %v, want %v", release, got, want)
		}
	}
}

// The caller of a name change waits only for a fatal signal before the change
// is made, and holding it there gives it no descriptor.
func TestHeldCallerWaitsOnlyForAFatalSignal(t *testing.T) {
	const child = "PW_TEST_HELD_CALLER"
	if os.Getenv(child) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		if out, err := cmd.CombinedOutput(); err != nil || !bytes.Contains(out, []byte("caller held")) {
			t.Fatalf("held caller: %v\n%s", err, out)
		}
		return
	}
	// The filter covers this process, so it answers its own notified calls.
	testutil.FailErr(t, "no new privileges", unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0))
	listener, err := applySeccomp()
	testutil.FailErr(t, "apply the filter", err)
	result := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		result <- unix.Mkdir("/never-made", 0o700)
	}()
	var n seccompNotif
	testutil.FailErr(t, "receive the call", ioctlPtr(listener, unix.SECCOMP_IOCTL_NOTIF_RECV, unsafe.Pointer(&n)))
	before := nextDescriptor(t, listener)
	if !holdCaller(&targetProcess{listener: listener, id: n.ID}, n) {
		t.Fatal("a waiting call counted as ended")
	}
	if after := nextDescriptor(t, listener); after != before {
		t.Fatalf("holding the caller moved its next descriptor from %d to %d", before, after)
	}
	if _, err := unix.FcntlInt(beyondDescriptors, unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Fatalf("the refused descriptor is open: %v", err)
	}
	// D is a wait only a fatal signal ends; an interruptible one is S.
	state := ""
	for deadline := time.Now().Add(5 * time.Second); state != "D" && time.Now().Before(deadline); runtime.Gosched() {
		raw, err := os.ReadFile("/proc/self/task/" + strconv.Itoa(int(n.PID)) + "/stat")
		testutil.FailErr(t, "read the caller's state", err)
		_, rest, _ := strings.Cut(string(raw), ") ")
		state = rest[:1]
	}
	if state != "D" {
		t.Fatalf("the held caller is in state %s, want D", state)
	}
	answerKernel(listener, pathCall{Notification: n.ID, Op: callMkdir}, pathResult{Errno: int(unix.EDOM)}, -1)
	if err := <-result; !errors.Is(err, unix.EDOM) {
		t.Fatalf("answer: %v, want EDOM", err)
	}
	if holdCaller(&targetProcess{listener: listener, id: n.ID}, n) {
		t.Fatal("a call that ended would be performed")
	}
	fmt.Println("caller held")
	os.Exit(0)
}

// nextDescriptor is the number the next opened descriptor gets. Listing them
// would itself be a notified call.
func nextDescriptor(t *testing.T, held int) int {
	t.Helper()
	fd, err := unix.Dup(held)
	testutil.FailErr(t, "duplicate a descriptor", err)
	testutil.FailErr(t, "close the duplicate", unix.Close(fd))
	return fd
}
