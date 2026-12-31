//go:build unix

package bgprocess_test

import (
	"context"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A dev server started from a shell with job control lives in its own process
// group and keeps the job's output pipe open; disposing the session must end
// it and return within the stop budget.
func TestDisposeSessionEndsJobsOutsideTheLeadersGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "job.pid")
	reg := newTestRegistry(t, bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	_, err := startBackground(context.Background(), reg, "sess-1", "proj-1", hostcmd.Request{
		Launch: exec.HostLaunch("bgprocess test"), ProjectDir: dir,
		Stages: []exec.Stage{{Name: "sh", Args: []string{"-c",
			fmt.Sprintf("set -m; sleep 30 & echo $! > %s; wait", strconv.Quote(pidFile))}}},
	}, hostcmd.NewRunner())
	testutil.FailErr(t, "start background", err)
	job, disarm := waitForJobPID(t, pidFile)

	testutil.FailErr(t, "dispose session processes", reg.Lifecycle.DisposeSession(t.Context(), "sess-1", bgprocess.TerminationChatDeleted))
	if reg.HasRunning("sess-1") {
		t.Fatal("session still has running processes after dispose")
	}
	testutil.WaitFor(t, "the job exits", func() bool { return !osprocess.Alive(job) })
	disarm()
}

func waitForJobPID(t *testing.T, path string) (int, func()) {
	t.Helper()
	var pid int
	testutil.WaitFor(t, "the job writes its pid", func() bool {
		raw, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(raw)))
		return err == nil && pid > 0
	})
	active := true
	t.Cleanup(func() {
		if active {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	return pid, func() { active = false }
}

func TestDetachedOutputHolder(t *testing.T) {
	switch os.Getenv("PW_BG_PIPE_HELPER") {
	case "holder":
		time.Sleep(time.Minute)
		os.Exit(0)
	case "leader":
		child := osexec.Command(os.Args[0], "-test.run=^TestDetachedOutputHolder$")
		child.Env = append(os.Environ(), "PW_BG_PIPE_HELPER=holder")
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		testutil.FailErr(t, "start detached output holder", child.Start())
		_, err := fmt.Fprintf(os.Stdout, "%d\n", child.Process.Pid)
		testutil.FailErr(t, "emit detached output holder pid", err)
		os.Exit(0)
	}
}

func TestDisposeSessionWaitsForBoundedDetachedOutputDrain(t *testing.T) {
	binary, err := os.Executable()
	testutil.FailErr(t, "locate test binary", err)
	dir := t.TempDir()
	reg := newTestRegistry(t, bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	handle, err := startBackground(context.Background(), reg, "sess-1", "proj-1", hostcmd.Request{
		Launch: exec.HostLaunch("detached output regression"), ProjectDir: dir,
		IOParams: hostcmd.IOParams{InlineEnv: map[string]string{"PW_BG_PIPE_HELPER": "leader"}},
		Stages:   []exec.Stage{{Name: binary, Args: []string{"-test.run=^TestDetachedOutputHolder$"}}},
	}, hostcmd.NewRunner())
	testutil.FailErr(t, "start background with detached output holder", err)
	var holderPID int
	testutil.WaitFor(t, "detached holder pid arrives on stdout", func() bool {
		snap, readErr := reg.Output.ReadRawOutput("sess-1", handle, 0)
		if readErr != nil {
			return false
		}
		var b strings.Builder
		for _, c := range snap.Output.Chunks {
			b.WriteString(c.Text)
		}
		line, _, ok := strings.Cut(b.String(), "\n")
		if !ok {
			return false
		}
		pid, convErr := strconv.Atoi(strings.TrimSpace(line))
		if convErr == nil && pid > 0 {
			holderPID = pid
			return true
		}
		return false
	})
	active := true
	t.Cleanup(func() {
		if active {
			_ = syscall.Kill(holderPID, syscall.SIGKILL)
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), exec.TerminateGrace+exec.PipelineWaitDelay+5*time.Second)
	defer cancel()
	testutil.FailErr(t, "dispose detached output drain", reg.Lifecycle.DisposeSession(ctx, "sess-1", bgprocess.TerminationChatDeleted))
	if !osprocess.Alive(holderPID) {
		active = false
	} else {
		_ = syscall.Kill(holderPID, syscall.SIGKILL)
		testutil.WaitFor(t, "detached holder exits after cleanup kill", func() bool { return !osprocess.Alive(holderPID) })
		active = false
	}
}
