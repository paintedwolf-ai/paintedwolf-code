//go:build linux

package linuxsandbox

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// filteredChildBound ends a child whose call nobody answers; its test binary
// prints every goroutine first.
const filteredChildBound = 20 * time.Second

// runFilteredChild runs the calling test again in a child that filters itself.
func runFilteredChild(t *testing.T, env ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 2*filteredChildBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.v", "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.timeout="+filteredChildBound.String())
	cmd.Env = append(os.Environ(), env...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("filtered child: %v (its bound: %v)\n%s", err, ctx.Err(), output)
	}
	return output
}

// filterOwnProcess applies the production filter to this process, which then
// answers its own notified calls. Call answered once it has answered the last:
// closing the listener makes the kernel refuse later ones, such as the files a
// coverage build writes at exit, instead of leaving them waiting. A test that
// fails closes it too, before the process ends.
func filterOwnProcess(t *testing.T) (listener int, answered func()) {
	t.Helper()
	// The kernel takes a filter only from a thread that gave up new privileges.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		t.Fatalf("no new privileges: %v", err)
	}
	listener, err := applySeccomp(false)
	if err != nil {
		t.Fatalf("apply production filter: %v", err)
	}
	answered = sync.OnceFunc(func() { _ = unix.Close(listener) })
	t.Cleanup(answered)
	return listener, answered
}

func TestAppliedSocketCreationFloor(t *testing.T) {
	if os.Getenv("PW_TEST_APPLIED_SOCKET_FILTER") != "1" {
		ackPath := filepath.Join(t.TempDir(), "applied-socket-ack")
		output := runFilteredChild(t, "PW_TEST_APPLIED_SOCKET_FILTER=1", "PW_TEST_APPLIED_SOCKET_ACK="+ackPath)
		ack, readErr := os.ReadFile(ackPath)
		if readErr != nil || string(ack) != "completed" {
			t.Fatalf("applied filter subprocess did not record completion ack: err=%v ack=%q\n%s", readErr, string(ack), output)
		}
		return
	}
	// Opened before the filter: a filtered open waits for the supervisor this test does not run.
	ack, err := os.OpenFile(os.Getenv("PW_TEST_APPLIED_SOCKET_ACK"), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("open completion ack: %v", err)
	}
	// This child owns its filter; no restriction touches the test runner.
	_, answered := filterOwnProcess(t)
	for _, flags := range []int{0, unix.SOCK_CLOEXEC, unix.SOCK_NONBLOCK, unix.SOCK_CLOEXEC | unix.SOCK_NONBLOCK} {
		for _, kind := range []int{unix.SOCK_DGRAM, unix.SOCK_RAW} {
			fd, err := unix.Socket(unix.AF_UNIX, kind|flags, 0)
			if err == nil {
				_ = unix.Close(fd)
			}
			if !errors.Is(err, unix.EACCES) {
				t.Fatalf("socket type %d flags %d: got %v, want EACCES", kind, flags, err)
			}
			pair, err := unix.Socketpair(unix.AF_UNIX, kind|flags, 0)
			if err == nil {
				_ = unix.Close(pair[0])
				_ = unix.Close(pair[1])
			}
			if !errors.Is(err, unix.EACCES) {
				t.Fatalf("socketpair type %d flags %d: got %v, want EACCES", kind, flags, err)
			}
		}
	}
	for _, family := range []int{unix.AF_VSOCK, unix.AF_BLUETOOTH, unix.AF_PACKET, unix.AF_TIPC, unix.AF_ALG} {
		fd, err := unix.Socket(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err == nil {
			_ = unix.Close(fd)
		}
		if !errors.Is(err, unix.EAFNOSUPPORT) {
			t.Fatalf("socket family %d: got %v, want EAFNOSUPPORT", family, err)
		}
	}
	for _, family := range []int{unix.AF_INET, unix.AF_INET6} {
		fd, err := unix.Socket(family, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("isolated socket family %d: %v", family, err)
		}
		_ = unix.Close(fd)
	}
	route, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		t.Fatalf("netlink route socket: %v", err)
	}
	_ = unix.Close(route)
	for _, kind := range []int{unix.SOCK_STREAM, unix.SOCK_SEQPACKET} {
		pair, err := unix.Socketpair(unix.AF_UNIX, kind|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("permitted socketpair type %d: %v", kind, err)
		}
		_ = unix.Close(pair[0])
		_ = unix.Close(pair[1])
	}
	answered()
	if _, err := ack.WriteString("completed"); err != nil {
		t.Fatalf("write completion ack: %v", err)
	}
	os.Exit(0)
}
