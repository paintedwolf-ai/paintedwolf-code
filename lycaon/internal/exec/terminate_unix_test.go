//go:build unix

package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// jobControlScript starts a job the shell moves into its own process group,
// the way an interactive shell runs every command, and waits on it. It needs
// bash: dash turns job control off without a terminal.
func jobControlScript(pidFile string) string {
	return fmt.Sprintf("set -m; sleep 30 & echo $! > %s; wait", strconv.Quote(pidFile))
}

func requireOwnGroup(t *testing.T, leader, job int) {
	t.Helper()
	pgid, err := syscall.Getpgid(job)
	testutil.FailErr(t, "job process group", err)
	if pgid == leader {
		t.Fatal("the shell kept its job in its own process group")
	}
}

func TestUnixGuardTerminateEndsJobsOutsideTheLeadersGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "job.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	cmd := exec.CommandContext(ctx, "bash", "-c", jobControlScript(pidFile))
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
	job := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(job, syscall.SIGKILL) })
	requireOwnGroup(t, cmd.Process.Pid, job)

	guard.terminate(cmd)
	waitErr := guard.wait(cmd)
	guard.release()
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGTERM {
		t.Fatalf("leader exit = %v, want SIGTERM before kill escalation", waitErr)
	}
	waitForProcessGone(t, job)
}

func TestUnixGuardTerminateEndsJobsOutsideTheLeadersGroupAfterLeaderExits(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "job.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	defer guard.release()

	script := fmt.Sprintf("set -m; sleep 30 & echo $! > %s; exit 0", strconv.Quote(pidFile))
	cmd := exec.CommandContext(ctx, "bash", "-c", script)
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
	job := waitForPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(job, syscall.SIGKILL) })
	requireOwnGroup(t, cmd.Process.Pid, job)

	testutil.FailErr(t, "guard wait", guard.wait(cmd))
	guard.terminate(cmd)
	guard.release()

	waitForProcessGone(t, job)
}

func TestUnixGuardTerminateKillsATreeIgnoringTerm(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "job.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	// Ignored signals survive exec, so the sleep ignores SIGTERM too.
	cmd := exec.CommandContext(ctx, "bash", "-c",
		fmt.Sprintf("trap '' TERM; set -m; sleep 30 & echo $! > %s; wait", strconv.Quote(pidFile)))
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd, nil))
	job := waitForPIDFile(t, pidFile)

	guard.terminate(cmd)
	waitErr := guard.wait(cmd)
	guard.release()
	var exitErr *exec.ExitError
	if !errors.As(waitErr, &exitErr) || exitErr.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("leader exit = %v, want SIGKILL after grace escalation", waitErr)
	}
	waitForProcessGone(t, job)
}

// A job in its own group inherits the pipeline's output pipe; the async wait
// has no delay of its own, so only ending that job lets Wait return.
func TestAsyncPipelineKillEndsJobsHoldingItsOutputPipe(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "job.pid")
	var stdout bytes.Buffer
	run, err := StartPipelineAsync(context.Background(),
		[]Stage{{Name: "bash", Args: []string{"-c", jobControlScript(pidFile)}}},
		ExecOpts{Launch: HostLaunch("exec test")}, &stdout, nil)
	testutil.FailErr(t, "start async", err)
	job := waitForPIDFile(t, pidFile)

	run.Kill()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = run.Wait()
	}()
	select {
	case <-done:
	case <-t.Context().Done():
		_ = syscall.Kill(job, syscall.SIGKILL)
		t.Fatal("async pipeline never settled after Kill")
	}
	waitForProcessGone(t, job)
}
