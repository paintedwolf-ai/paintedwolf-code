//go:build linux

package confine_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/confine/linuxsandbox"
)

// waitingCall is a call running on a thread of its own.
type waitingCall struct {
	tid    int
	result chan error
}

// startWaiting runs call and returns once its thread waits in it.
func startWaiting(call func() error) (waitingCall, error) {
	thread, result := make(chan int, 1), make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		thread <- unix.Gettid()
		result <- call()
	}()
	w := waitingCall{tid: <-thread, result: result}
	for {
		raw, err := os.ReadFile("/proc/self/task/" + strconv.Itoa(w.tid) + "/stat")
		if err != nil {
			return w, err
		}
		_, state, _ := strings.Cut(string(raw), ") ")
		if strings.HasPrefix(state, "S") || strings.HasPrefix(state, "D") {
			return w, nil
		}
		runtime.Gosched()
	}
}

func within(what string, done <-chan error) error {
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		return errors.New(what + " did not end")
	}
}

// unboundedWait is a call that waits for something only release brings.
type unboundedWait struct {
	name          string
	call, release func() error
}

func unboundedWaits(dir string) ([]unboundedWait, error) {
	written, read := filepath.Join(dir, "written"), filepath.Join(dir, "read")
	if err := errors.Join(unix.Mkfifo(written, 0o600), unix.Mkfifo(read, 0o600)); err != nil {
		return nil, err
	}
	// A backlog of zero holds one connection, so the next connect waits.
	listener, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := errors.Join(unix.Bind(listener, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}), unix.Listen(listener, 0)); err != nil {
		return nil, err
	}
	address, err := unix.Getsockname(listener)
	if err != nil {
		return nil, err
	}
	connect := func() error {
		fd, err := unix.Socket(unix.AF_INET, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			return err
		}
		return unix.Connect(fd, address)
	}
	if err := connect(); err != nil {
		return nil, err
	}
	open := func(path string, flags int) func() error {
		return func() error {
			_, err := unix.Open(path, flags|unix.O_CLOEXEC, 0o600)
			return err
		}
	}
	return []unboundedWait{
		{"connect", connect, func() error {
			_, _, first := unix.Accept(listener)
			_, _, second := unix.Accept(listener)
			return errors.Join(first, second)
		}},
		{"pipe without a reader", open(written, unix.O_CREAT|unix.O_WRONLY), open(written, unix.O_RDONLY)},
		// The writer sends nothing: that it opened the pipe ends the wait.
		{"pipe without a writer", open(read, unix.O_CREAT|unix.O_RDONLY), open(read, unix.O_WRONLY)},
	}, nil
}

func waitsProbe() int {
	dir := os.Getenv(linuxProbePathsEnv)
	waits, err := unboundedWaits(dir)
	if err != nil {
		fmt.Println("prepare waits:", err)
		return 2
	}
	failed := 0
	report := func(name string, err error) {
		if err != nil {
			fmt.Printf("%s: %v\n", name, err)
			failed = 3
		}
	}
	for _, wait := range waits {
		report(wait.name, unboundedWaitProbe(wait, filepath.Join(dir, "beside")))
	}
	report("slow open", slowOpenProbe(filepath.Join(dir, "ordinary")))
	return failed
}

// unboundedWaitProbe changes names while the call waits, signals its thread, and
// lets the call end.
func unboundedWaitProbe(wait unboundedWait, beside string) error {
	waiting, err := startWaiting(wait.call)
	if err != nil {
		return err
	}
	changed := make(chan error, 1)
	go func() { changed <- changeNames(beside) }()
	if err := within("a name change beside it", changed); err != nil {
		return err
	}
	handled := make(chan os.Signal, 1)
	signal.Notify(handled, unix.SIGTERM)
	defer signal.Stop(handled)
	if err := unix.Tgkill(os.Getpid(), waiting.tid, unix.SIGTERM); err != nil {
		return err
	}
	select {
	case <-handled:
	case err := <-waiting.result:
		return fmt.Errorf("the call did not wait: %w", err)
	case <-time.After(10 * time.Second):
		return errors.New("the signal waited for the call")
	}
	released := make(chan error, 1)
	go func() { released <- wait.release() }()
	return errors.Join(within("the other end", released), within("the call", waiting.result))
}

// slowOpenProbe stops the performer so that an open of an ordinary file takes
// long, and leaves a signal to the process pending for the opening thread.
func slowOpenProbe(path string) error {
	performer, err := performerProcess()
	if err != nil {
		return err
	}
	handled := make(chan os.Signal, 1)
	signal.Notify(handled, unix.SIGTERM)
	defer signal.Stop(handled)
	if err := unix.Kill(performer, unix.SIGSTOP); err != nil {
		return err
	}
	resume := func() error { return unix.Kill(performer, unix.SIGCONT) }
	waiting, err := startWaiting(func() error {
		_, err := unix.Open(path, unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o600)
		return err
	})
	if err != nil {
		return errors.Join(err, resume())
	}
	// Named by a thread's number, the process gets the signal and that thread
	// is the first choice to handle it.
	if err := unix.Kill(waiting.tid, unix.SIGTERM); err != nil {
		return errors.Join(err, resume())
	}
	select {
	case err := <-waiting.result:
		return errors.Join(fmt.Errorf("the open ended without the performer: %w", err), resume())
	case <-time.After(500 * time.Millisecond):
	}
	if err := resume(); err != nil {
		return err
	}
	if err := within("the open", waiting.result); err != nil {
		return err
	}
	select {
	case <-handled:
		return nil
	case <-time.After(10 * time.Second):
		return errors.New("the signal was lost")
	}
}

func performerProcess() (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile("/proc/" + entry.Name() + "/cmdline")
		if err == nil && bytes.Contains(raw, []byte("\x00"+linuxsandbox.PerformerFlag+"\x00")) {
			return pid, nil
		}
	}
	return 0, errors.New("no performer in the sandbox")
}

// A connect nobody answers and an open of a pipe nobody else opens hold up
// neither a signal their process handles nor the name changes beside them. An
// open of an ordinary file never fails for a signal, however long it takes.
func TestLinuxWaitingCallsLeaveSignalsAndNameChangesRunning(t *testing.T) {
	self := requireLinuxSandbox(t)
	dir := t.TempDir()
	status, out := linuxConfinedRun(t, self, denyConfinement(dir), append(probeEnv("waits"), linuxProbePathsEnv+"="+dir), self, probeTestFlag)
	if status.ExitStatus() != 0 {
		t.Fatalf("waits: exit %d: %s", status.ExitStatus(), out)
	}
}
