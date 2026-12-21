//go:build unix

package exec

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/osprocess"
	"github.com/lycaon/lycaon/internal/testutil"
)

const terminalHelperEnv = "PW_TEST_TERMINAL_HELPER"

func newHeldPipe(t *testing.T) *os.File {
	t.Helper()
	holdRead, holdWrite, err := os.Pipe()
	testutil.FailErr(t, "create child hold pipe", err)
	t.Cleanup(func() {
		_ = holdWrite.Close()
		_ = holdRead.Close()
	})
	return holdRead
}

func registerKillOnCleanup(t *testing.T) func(shellPID, helperPID int) {
	t.Helper()
	var mu sync.Mutex
	var shellInc, helperInc osprocess.Incarnation
	var hasShell, hasHelper bool
	t.Cleanup(func() {
		mu.Lock()
		sInc, sOK := shellInc, hasShell
		hInc, hOK := helperInc, hasHelper
		mu.Unlock()
		if sOK {
			_ = osprocess.SignalGroup(sInc, syscall.SIGKILL)
			_ = osprocess.Signal(sInc, syscall.SIGKILL)
		}
		if hOK {
			_ = osprocess.Signal(hInc, syscall.SIGKILL)
		}
	})
	return func(shellPID, helperPID int) {
		mu.Lock()
		defer mu.Unlock()
		if inc, ok := osprocess.IncarnationOf(shellPID); ok {
			shellInc, hasShell = inc, true
		}
		if inc, ok := osprocess.IncarnationOf(helperPID); ok {
			helperInc, hasHelper = inc, true
		}
	}
}

func waitForShellAndHelperPIDs(t *testing.T, path string) (int, int) {
	t.Helper()
	var shellPID, helperPID int
	testutil.WaitFor(t, "the shell and descendant report their pids at "+path, func() bool {
		raw, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		fields := strings.Fields(string(raw))
		if len(fields) != 2 {
			return false
		}
		s, err1 := strconv.Atoi(fields[0])
		h, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || s <= 0 || h <= 0 {
			return false
		}
		shellPID, helperPID = s, h
		return true
	})
	return shellPID, helperPID
}

func TestRunInOwnGroupEndsWhatTheCommandLeftBehind(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "helper.pid")
	tmpFile := filepath.Join(dir, "helper.pid.tmp")
	holdRead := newHeldPipe(t)
	recordPIDs := registerKillOnCleanup(t)

	cmd, cleanup, err := PrepareCommand(context.Background(), "sh",
		[]string{"-c", fmt.Sprintf("exec 3<&0; cat <&3 >/dev/null & echo $! > %s && mv %s %s", strconv.Quote(tmpFile), strconv.Quote(tmpFile), strconv.Quote(pidFile))},
		ExecOpts{Launch: HostLaunch("exec test")})
	testutil.FailErr(t, "prepare", err)
	defer cleanup()
	cmd.Stdin = holdRead

	testutil.FailErr(t, "run", RunInOwnGroup(t.Context(), cmd))
	helper := waitForPIDFile(t, pidFile)
	recordPIDs(0, helper)
	waitForProcessGone(t, helper)
}

// Interactive shells ignore SIGTERM.
func TestRunInOwnGroupCancellationKillsAShellIgnoringTerm(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "helper.pid")
	tmpFile := filepath.Join(dir, "helper.pid.tmp")
	holdRead := newHeldPipe(t)
	recordPIDs := registerKillOnCleanup(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cmd, cleanup, err := PrepareCommand(ctx, "sh",
		[]string{"-c", fmt.Sprintf("trap '' TERM; exec 3<&0; cat <&3 >/dev/null & printf '%%s %%s\\n' \"$$\" \"$!\" > %s && mv %s %s; wait", strconv.Quote(tmpFile), strconv.Quote(tmpFile), strconv.Quote(pidFile))},
		ExecOpts{Launch: HostLaunch("exec test")})
	testutil.FailErr(t, "prepare", err)
	defer cleanup()
	cmd.Stdin = holdRead

	// Separate launch acknowledgment from cancellation so canceling ctx exercises
	// the acknowledged child's exit contract instead of aborting startup handoff.
	group, err := StartInOwnGroup(t.Context(), cmd)
	testutil.FailErr(t, "start owned group", err)
	shellPID, helperPID := waitForShellAndHelperPIDs(t, pidFile)
	recordPIDs(shellPID, helperPID)
	cancel()

	err = group.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("run error = %v, want the killed shell's exit", err)
	}
	waitForProcessGone(t, shellPID)
	waitForProcessGone(t, helperPID)
}

func readShellAndHelperPIDs(ctx context.Context, r *os.File) (int, int, error) {
	type lineResult struct {
		line string
		err  error
	}
	ch := make(chan lineResult, 1)
	go func() {
		line, err := bufio.NewReader(r).ReadString('\n')
		ch <- lineResult{line: line, err: err}
	}()
	select {
	case <-ctx.Done():
		_ = r.Close()
		return 0, 0, ctx.Err()
	case res := <-ch:
		if res.err != nil {
			return 0, 0, res.err
		}
		fields := strings.Fields(res.line)
		if len(fields) != 2 {
			return 0, 0, fmt.Errorf("unexpected pid line %q", res.line)
		}
		s, err1 := strconv.Atoi(fields[0])
		h, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || s <= 0 || h <= 0 {
			return 0, 0, fmt.Errorf("invalid pid line %q", res.line)
		}
		return s, h, nil
	}
}

func TestRunInOwnGroupStartupOverlapCancellationKillsShellIgnoringTermAndDescendants(t *testing.T) {
	holdRead := newHeldPipe(t)
	pidRead, pidWrite, err := os.Pipe()
	testutil.FailErr(t, "create pid report pipe", err)
	t.Cleanup(func() {
		_ = pidWrite.Close()
		_ = pidRead.Close()
	})
	recordPIDs := registerKillOnCleanup(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cmd, cleanup, err := PrepareCommand(ctx, "sh",
		[]string{"-c", `trap '' TERM; exec 3<&0; cat <&3 >/dev/null & printf '%s %s\n' "$$" "$!"; wait`},
		ExecOpts{Launch: HostLaunch("exec test")})
	testutil.FailErr(t, "prepare", err)
	defer cleanup()
	cmd.Stdin = holdRead
	cmd.Stdout = pidWrite

	var hookCalled atomic.Bool
	var hookErr atomic.Pointer[error]
	var shellPID, helperPID atomic.Int64
	hook := func(launchCtx, handoffCtx context.Context, target *exec.Cmd) {
		if target != cmd || launchCtx != ctx {
			return
		}
		hookCalled.Store(true)
		sPID, hPID, readErr := readShellAndHelperPIDs(handoffCtx, pidRead)
		if readErr != nil {
			hookErr.Store(&readErr)
		} else {
			shellPID.Store(int64(sPID))
			helperPID.Store(int64(hPID))
			recordPIDs(sPID, hPID)
		}
		cancel()
		<-handoffCtx.Done()
	}
	confine.OnLaunchReleaseForTest.Store(&hook)
	t.Cleanup(func() { confine.OnLaunchReleaseForTest.Store(nil) })

	err = RunInOwnGroup(t.Context(), cmd)
	if !hookCalled.Load() {
		t.Fatal("launch release hook did not run")
	}
	if errPtr := hookErr.Load(); errPtr != nil {
		t.Fatalf("read shell and descendant pids during launch overlap: %v", *errPtr)
	}
	if !errors.Is(err, confine.ErrLaunchAcknowledgment) || !errors.Is(err, context.Canceled) {
		t.Fatalf("run error = %v, want ErrLaunchAcknowledgment wrapping context.Canceled", err)
	}
	waitForProcessGone(t, int(shellPID.Load()))
	waitForProcessGone(t, int(helperPID.Load()))
}

// An engine started from a shell holds that terminal; a child that reads it
// fails fast instead of stopping as a background job.
func TestRunInOwnGroupDetachesFromTheEnginesTerminal(t *testing.T) {
	result := filepath.Join(t.TempDir(), "result")
	helper := exec.Command(os.Args[0], "-test.run=^TestRunInOwnGroupTerminalHelperProcess$")
	helper.Env = append(os.Environ(), terminalHelperEnv+"="+result)
	terminal, err := startWithPTY(helper, WinSize{Cols: 80, Rows: 24})
	testutil.FailErr(t, "start helper under a terminal", err)
	defer terminal.Close()
	go func() { _, _ = io.Copy(io.Discard, terminal) }()

	done := make(chan error, 1)
	go func() { done <- helper.Wait() }()
	select {
	case err := <-done:
		testutil.FailErr(t, "helper", err)
	case <-t.Context().Done():
		_ = helper.Process.Kill()
		t.Fatal("helper never finished")
	}
	raw, err := os.ReadFile(result)
	testutil.FailErr(t, "read helper result", err)
	if got := strings.TrimSpace(string(raw)); got != "answered" {
		t.Fatalf("command touching the terminal: %s, want it to answer", got)
	}
}

// TestRunInOwnGroupTerminalHelperProcess is the engine holding a terminal, not
// a test. It runs only when the parent case starts it under a pty.
func TestRunInOwnGroupTerminalHelperProcess(t *testing.T) {
	result := os.Getenv(terminalHelperEnv)
	if result == "" {
		t.Skip("helper process for TestRunInOwnGroupDetachesFromTheEnginesTerminal")
	}
	ctx := t.Context()
	cmd, cleanup, err := PrepareCommand(ctx, "sh",
		[]string{"-c", `if (: < /dev/tty) 2>/dev/null; then read -r line < /dev/tty; fi; echo answered`},
		ExecOpts{Launch: HostLaunch("exec test")})
	testutil.FailErr(t, "prepare", err)
	defer cleanup()
	var stdout bytes.Buffer
	cmd.Stdout = &stdout

	err = RunInOwnGroup(t.Context(), cmd)
	outcome := strings.TrimSpace(stdout.String())
	switch {
	case ctx.Err() != nil:
		outcome = "stopped until canceled"
	case err != nil:
		outcome = "failed: " + err.Error()
	}
	testutil.FailErr(t, "write result", os.WriteFile(result, []byte(outcome), 0o600))
}
