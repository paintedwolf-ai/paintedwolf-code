//go:build unix

package exec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// jobControlScript starts a job the shell moves into its own process group,
// the way an interactive shell runs every command, and waits on it.
func jobControlScript(pidFile string) string {
	return fmt.Sprintf("set -m; sleep 30 & echo $! > %s; wait", strconv.Quote(pidFile))
}

func requireOwnGroup(t *testing.T, leader, job int) {
	t.Helper()
	pgid, err := syscall.Getpgid(job)
	testutil.FailErr(t, "job process group", err)
	if pgid == leader {
		t.Skip("this shell keeps monitor-mode jobs in its own process group")
	}
}

func TestUnixGuardTerminateEndsJobsOutsideTheLeadersGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "job.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	cmd := exec.CommandContext(ctx, "sh", "-c", jobControlScript(pidFile))
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	waited := false
	released := false
	var job int
	defer func() {
		if !waited {
			guard.terminate(cmd)
			_ = guard.wait(cmd)
		}
		if !released {
			guard.release()
		}
		if job > 0 {
			waitForProcessGone(t, job)
		}
	}()
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd))
	job = waitForPIDFile(t, pidFile)
	requireOwnGroup(t, cmd.Process.Pid, job)

	guard.terminate(cmd)
	waitErr := guard.wait(cmd)
	waited = true
	guard.release()
	released = true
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

	script := fmt.Sprintf("set -m; sleep 30 & echo $! > %s; exit 0", strconv.Quote(pidFile))
	cmd := exec.CommandContext(ctx, "sh", "-c", script)
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	waited := false
	released := false
	var job int
	defer func() {
		if !waited {
			guard.terminate(cmd)
			_ = guard.wait(cmd)
		}
		if !released {
			guard.release()
		}
		if job > 0 {
			waitForProcessGone(t, job)
		}
	}()
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd))
	job = waitForPIDFile(t, pidFile)
	requireOwnGroup(t, cmd.Process.Pid, job)

	testutil.FailErr(t, "guard wait", guard.wait(cmd))
	waited = true
	guard.terminate(cmd)
	guard.release()
	released = true

	waitForProcessGone(t, job)
}

func TestUnixGuardTerminateKillsATreeIgnoringTerm(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "job.pid")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	guard, err := newRunGuard(ProcessPriorityNormal)
	testutil.FailErr(t, "newRunGuard", err)
	// Ignored signals survive exec, so the sleep ignores SIGTERM too.
	cmd := exec.CommandContext(ctx, "sh", "-c",
		fmt.Sprintf("trap '' TERM; set -m; sleep 30 & echo $! > %s; wait", strconv.Quote(pidFile)))
	guard.configure(cmd)
	testutil.FailErr(t, "start leader", cmd.Start())
	testutil.FailErr(t, "guard onStarted", guard.onStarted(cmd))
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
		[]Stage{{Name: "sh", Args: []string{"-c", jobControlScript(pidFile)}}},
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

func TestPTYKillEndsTheWholeSessionAndSparesOthers(t *testing.T) {
	other := exec.Command("/bin/sh", "-c", "exec sleep 60")
	other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	testutil.FailErr(t, "start unrelated process", other.Start())
	otherInc, ok := osprocess.IncarnationOf(other.Process.Pid)
	if !ok {
		t.Fatal("unrelated process incarnation unreadable")
	}
	t.Cleanup(func() {
		_ = osprocess.Signal(otherInc, syscall.SIGKILL)
		_ = other.Wait()
	})

	session, err := StartPTY(t.Context(), "/bin/sh", []string{
		"-c",
		`sleep 120 & child=$!; printf 'READY %s %s\n' "$$" "$child"; wait`,
	}, PTYOpts{
		Launch:         HostLaunch("pty test"),
		NoTimeout:      true,
		MaxOutputBytes: 4096,
	})
	testutil.FailErr(t, "StartPTY", err)
	t.Cleanup(func() { _ = session.Close() })

	type readyPIDs struct {
		leader int
		child  int
		err    error
	}
	readyCh := make(chan readyPIDs, 1)
	go func() {
		scanner := bufio.NewScanner(session)
		for scanner.Scan() {
			fields := strings.Fields(strings.TrimSpace(scanner.Text()))
			if len(fields) == 3 && fields[0] == "READY" {
				lpid, err1 := strconv.Atoi(fields[1])
				cpid, err2 := strconv.Atoi(fields[2])
				if err1 == nil && err2 == nil {
					readyCh <- readyPIDs{leader: lpid, child: cpid}
					return
				}
			}
		}
		readyCh <- readyPIDs{err: errors.New("pty closed before READY line")}
	}()

	pids := testutil.Receive(t, "PTY child readiness", readyCh)
	testutil.FailErr(t, "read PTY readiness", pids.err)

	leaderInc, ok := osprocess.IncarnationOf(pids.leader)
	if !ok {
		t.Fatalf("leader incarnation %d unreadable", pids.leader)
	}
	childInc, ok := osprocess.IncarnationOf(pids.child)
	if !ok {
		t.Fatalf("descendant incarnation %d unreadable", pids.child)
	}
	t.Cleanup(func() {
		_ = osprocess.Signal(childInc, syscall.SIGKILL)
		_ = osprocess.Signal(leaderInc, syscall.SIGKILL)
	})
	if leaderInc.Ended() || childInc.Ended() {
		t.Fatalf("expected both leader (%d) and descendant (%d) alive before Kill", pids.leader, pids.child)
	}

	session.Kill()
	_ = session.Wait()
	_ = session.Close()

	testutil.WaitFor(t, "PTY session leader ended after Kill", leaderInc.Ended)
	testutil.WaitFor(t, "PTY session descendant ended after Kill", childInc.Ended)
	if otherInc.Ended() {
		t.Fatalf("unrelated process %d was killed by PTY Kill", other.Process.Pid)
	}
}
