//go:build linux

package exec

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

func startDetached(t *testing.T, script string) (*Detached, string) {
	t.Helper()
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "READY="+ready)
	started, err := StartDetached(cmd, 200*time.Millisecond)
	testutil.FailErr(t, "start", err)
	t.Cleanup(func() { started.Stop() })
	return started, ready
}

func TestStoppingAReapedProgramNeverSignalsItsReleasedGroup(t *testing.T) {
	started, _ := startDetached(t, "exit 3")
	testutil.AwaitClosed(t, "the program is collected", started.done)
	started.signalGroup = func(osprocess.Incarnation, syscall.Signal) error {
		t.Error("Stop signalled a group whose leader had been collected")
		return nil
	}
	started.Stop()
}

func TestStoppingKeepsTheExitedLeaderUntilItsStubbornChildIsKilled(t *testing.T) {
	started, ready := startDetached(t, `(trap '' TERM; echo > "$READY"; while :; do sleep 0.05; done) & wait`)
	testutil.WaitFor(t, "the stubborn child is ready", func() bool { _, err := os.Stat(ready); return err == nil })
	var signals []syscall.Signal
	started.signalGroup = func(leader osprocess.Incarnation, sig syscall.Signal) error {
		if _, err := os.Stat("/proc/" + strconv.Itoa(started.PID())); err != nil {
			t.Errorf("the leader was collected before group signal %v: %v", sig, err)
		}
		signals = append(signals, sig)
		return procsignal.SignalGroup(leader, sig)
	}
	started.Stop()
	if !slices.Equal(signals, []syscall.Signal{syscall.SIGTERM, syscall.SIGKILL}) {
		t.Fatalf("the group was sent %v", signals)
	}
	testutil.WaitFor(t, "the group ends", func() bool { return syscall.Kill(-started.PID(), 0) == syscall.ESRCH })
}

// Nobody could stop a program that has no identity, so it is not started.
func TestAProgramWithoutAnIdentityDoesNotStayStarted(t *testing.T) {
	cmd := exec.Command("/bin/sh", "-c", "read _")
	stdin, err := cmd.StdinPipe()
	testutil.FailErr(t, "give it something to wait for", err)
	defer func() { _ = stdin.Close() }()
	nobodyIdentified.Store(true)
	started, err := StartDetached(cmd, time.Hour)
	nobodyIdentified.Store(false)
	if err == nil {
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		t.Fatalf("program %d started without an identity", started.PID())
	}
	waitForProcessGone(t, cmd.Process.Pid)
}
