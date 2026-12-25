//go:build unix

package exec

import (
	"bufio"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/exec/internal/procsignal"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

// startRecorded starts a command in a session of its own whose shell starts one
// program and then runs rest. The program's arguments name way.
func startRecorded(t *testing.T, way, rest string) (cmd *exec.Cmd, first, program osprocess.Incarnation) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), way)
	testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "file"), nil, 0o600))
	cmd = exec.Command("/bin/sh", "-c", `(exec tail -f "$FILE") >/dev/null & echo $!; `+rest)
	cmd.Env = append(os.Environ(), "FILE="+filepath.Join(dir, "file"))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	out, err := cmd.StdoutPipe()
	testutil.FailErr(t, "pipe the command's output", err)
	testutil.FailErr(t, "start command", cmd.Start())
	var known bool
	first, known = osprocess.IncarnationOf(cmd.Process.Pid)
	lines := bufio.NewScanner(out)
	if !known || !lines.Scan() {
		t.Fatal("the command started no program")
	}
	pid, err := strconv.Atoi(lines.Text())
	testutil.FailErr(t, "read the program's pid", err)
	testutil.WaitFor(t, "the program runs", func() bool { return argumentsName(osprocess.Incarnation{PID: pid}, way) })
	if program, known = osprocess.IncarnationOf(pid); !known {
		t.Fatal("the program ended at once")
	}
	t.Cleanup(func() { _ = procsignal.Signal(program, syscall.SIGKILL) })
	return cmd, first, program
}

// A later engine has only the record of a command's first process. The end by it
// is complete exactly when no program of the command can run, and it leaves alone
// whom nothing proves to be the command's.
func TestARecordedCommandHasEndedOnlyWithAllItsPrograms(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		way, rest string
		gone      bool // the first process, before the end
		ends      bool
	}{
		"it runs":                               {way: "plain", rest: "wait", ends: true},
		"its first process has gone":            {way: "plain", rest: "exit 0", gone: true},
		"a program refuses its signal":          {way: stopRefused, rest: "wait"},
		"a program outlives its signal":         {way: stopIgnored, rest: "wait"},
		"the process table cannot be read":      {way: stopUnlisted, rest: "wait"},
		"and its first process has gone before": {way: stopUnlisted, rest: "exit 0", gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd, first, program := startRecorded(t, tc.way, tc.rest)
			waited := make(chan struct{})
			go func() { _ = cmd.Wait(); close(waited) }()
			if tc.gone {
				testutil.AwaitClosed(t, "the first process ends", waited)
			}
			err := EndRecorded(first)
			running := program.Phase().MayRun()
			if errors.Is(err, ErrStopIncomplete) == tc.ends || running == tc.ends {
				t.Fatalf("the end returned %v and the program runs: %t, want all ended: %t", err, running, tc.ends)
			}
			if RecordedMayRun(first) == tc.ends {
				t.Errorf("the record says the command may run: %t", !tc.ends)
			}
			if tc.ends {
				return
			}
			testutil.FailErr(t, "end the program", procsignal.Signal(program, syscall.SIGKILL))
			testutil.WaitFor(t, "the program ends", func() bool { return !program.Phase().MayRun() })
			testutil.FailErr(t, "end again", EndRecorded(first))
			if RecordedMayRun(first) {
				t.Error("the command has ended and its record says that it may run")
			}
		})
	}
}

// Who settles the command's folder later learns each program that its stop left.
func TestAnIncompleteStopRecordsThePrograms(t *testing.T) {
	t.Parallel()
	for _, way := range []string{stopRefused, stopIgnored} {
		t.Run(way, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(t.TempDir(), way)
			testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "file"), nil, 0o600))
			var mu sync.Mutex
			var recorded []osprocess.Incarnation
			plan := HostLaunch("exec test")
			plan.RecordStart = func(first osprocess.Incarnation) error {
				mu.Lock()
				defer mu.Unlock()
				recorded = append(recorded, first)
				return nil
			}
			reported := filepath.Join(dir, "program.pid")
			cmd, cleanup, err := PrepareCommand(context.WithoutCancel(t.Context()), "/bin/sh",
				[]string{"-c", `cd "$0" && { tail -f "$0/file" & echo $! > next && mv next program.pid; wait; }`, dir}, ExecOpts{Launch: plan})
			testutil.FailErr(t, "prepare", err)
			defer cleanup()
			group, err := StartInOwnGroup(t.Context(), cmd)
			testutil.FailErr(t, "start", err)
			program, ok := osprocess.IncarnationOf(waitForPIDFile(t, reported))
			if !ok {
				t.Fatal("the program ended at once")
			}
			defer func() { _ = procsignal.Signal(program, syscall.SIGKILL) }()
			testutil.WaitFor(t, "the program runs", func() bool { return argumentsName(program, way) })
			if guard := group.guard.(*unixGuard); !guard.supervised {
				keepJobsOutOfTheGroupSignal(guard)
			}
			group.Stop()
			if err := group.Wait(); !errors.Is(err, ErrStopIncomplete) {
				t.Fatalf("the stop returned %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Contains(recorded, program) {
				t.Errorf("recorded %v, want program %v among them", recorded, program)
			}
		})
	}
}
