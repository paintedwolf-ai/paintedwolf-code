//go:build (darwin && cgo) || linux

package hostprocess

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/lineage"
	"github.com/lycaon/lycaon/internal/testutil"
)

// startSleep starts a real child; a non-nil lineage makes it that lineage's
// descendant the way a confined launch does.
func startSleep(t *testing.T, line *lineage.Lineage) (*exec.Cmd, chan struct{}, *error) {
	t.Helper()
	child := exec.Command("/bin/sleep", "60")
	if line != nil {
		child.ExtraFiles = []*os.File{line.ChildFile()}
	}
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	if line != nil {
		line.Started()
	}
	done := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = child.Wait()
		close(done)
	}()
	t.Cleanup(func() { _ = child.Process.Kill(); <-done })
	return child, done, &waitErr
}

// Only the session that started a process signals it, and only while the
// observed instance is the one running.
func TestSignalReachesOnlyTheSessionsOwnInstance(t *testing.T) {
	service := New()
	line, err := lineage.Open("command:call_1", "task")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = line.Close() })
	child, done, waitErr := startSleep(t, line)
	target, err := Observe(child.Process.Pid)
	testutil.FailErr(t, "observe child", err)
	forged := target
	forged.Instance += "0"
	if err := service.Signal(t.Context(), "task", forged, "TERM"); !errors.Is(err, ErrStale) {
		t.Fatalf("changed instance: %v", err)
	}
	if err := service.Signal(t.Context(), "other-task", target, "TERM"); !errors.Is(err, ErrNotOwned) {
		t.Fatalf("another session signaled this session's process: %v", err)
	}
	testutil.FailErr(t, "signal owned child", service.Signal(t.Context(), "task", target, "TERM"))
	select {
	case <-done:
	case <-t.Context().Done():
		t.Fatal("owned child did not exit")
	}
	if *waitErr == nil || child.ProcessState == nil {
		t.Fatalf("owned child exited without signal error: err=%v state=%v", *waitErr, child.ProcessState)
	}
	ws, ok := child.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Fatalf("owned child exit status = %v (signaled=%v sig=%v), want SIGTERM", child.ProcessState, ok && ws.Signaled(), ws.Signal())
	}
	if err := service.Signal(t.Context(), "task", target, "TERM"); err == nil {
		t.Fatal("an exited process was signaled")
	}
}

// A process no launch of the session started is never the session's to signal,
// and it keeps running.
func TestSignalRefusesAProcessTheSessionDidNotStart(t *testing.T) {
	other, err := lineage.Open("command:call_2", "other-session")
	testutil.FailErr(t, "open lineage", err)
	t.Cleanup(func() { _ = other.Close() })
	for name, line := range map[string]*lineage.Lineage{"host": nil, "other session": other} {
		t.Run(name, func(t *testing.T) {
			child, _, _ := startSleep(t, line)
			observed, err := Observe(child.Process.Pid)
			testutil.FailErr(t, "observe child", err)
			if err := New().Signal(t.Context(), "task", observed, "KILL"); !errors.Is(err, ErrNotOwned) {
				t.Fatalf("unowned process signaled: %v", err)
			}
			if current, err := Observe(child.Process.Pid); err != nil || !sameInstance(current, observed) {
				t.Fatal("the refused signal reached the process")
			}
		})
	}
}

func TestVisibleProcessesAndProcessExists(t *testing.T) {
	self := os.Getpid()
	if !ProcessExists(self) {
		t.Fatalf("expected current process %d to exist", self)
	}
	if ProcessExists(0) || ProcessExists(-1) || ProcessExists(9999999) {
		t.Fatal("expected invalid or out-of-range PID not to exist")
	}

	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatalf("start /bin/sleep: %v", err)
	}
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})
	childPID := child.Process.Pid
	if !ProcessExists(childPID) {
		t.Fatalf("expected child process %d to exist", childPID)
	}

	procs, err := VisibleProcesses(t.Context(), "")
	if err != nil {
		t.Fatalf("VisibleProcesses: %v", err)
	}
	if len(procs) == 0 {
		t.Fatal("expected non-empty visible process list")
	}
	foundChild := false
	for _, p := range procs {
		if p.PID == childPID {
			foundChild = true
			if p.Command == "" || p.Name == "" || p.Instance == "" || p.StartOrder == 0 {
				t.Fatalf("expected non-empty Command and Name for child: %+v", p)
			}
			break
		}
	}
	if !foundChild {
		t.Fatalf("expected child PID %d in VisibleProcesses", childPID)
	}
}
