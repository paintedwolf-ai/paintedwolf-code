//go:build unix

package exec

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const terminalHelperEnv = "PW_TEST_TERMINAL_HELPER"

func TestRunInOwnGroupEndsWhatTheCommandLeftBehind(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "helper.pid")
	cmd, cleanup, err := PrepareCommand(context.Background(), "sh",
		[]string{"-c", fmt.Sprintf("sleep 30 & echo $! > %s", strconv.Quote(pidFile))},
		ExecOpts{Launch: HostLaunch("exec test")})
	testutil.FailErr(t, "prepare", err)
	defer cleanup()

	testutil.FailErr(t, "run", RunInOwnGroup(t.Context(), cmd))
	helper := waitForPIDFile(t, pidFile)
	waitForProcessGone(t, helper)
}

// Interactive shells ignore SIGTERM.
func TestRunInOwnGroupCancellationKillsAShellIgnoringTerm(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "helper.pid")
	tmpFile := filepath.Join(dir, "helper.pid.tmp")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	cmd, cleanup, err := PrepareCommand(ctx, "sh",
		[]string{"-c", fmt.Sprintf("trap '' TERM; sleep 30 & echo $! > %s && mv %s %s; wait", strconv.Quote(tmpFile), strconv.Quote(tmpFile), strconv.Quote(pidFile))},
		ExecOpts{Launch: HostLaunch("exec test")})
	testutil.FailErr(t, "prepare", err)
	defer cleanup()

	// Separate launch acknowledgment from cancellation so canceling ctx exercises
	// the acknowledged child's exit contract instead of aborting startup handoff.
	group, err := StartInOwnGroup(t.Context(), cmd)
	testutil.FailErr(t, "start owned group", err)
	helper := waitForPIDFile(t, pidFile)
	leader := cmd.Process.Pid
	cancel()

	err = group.Wait()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("run error = %v, want the killed shell's exit", err)
	}
	waitForProcessGone(t, leader)
	waitForProcessGone(t, helper)
}

func TestProcessGroupStartupOverlapAbortKillsShellIgnoringTermAndDescendants(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "helper.pid")
	tmpFile := filepath.Join(dir, "helper.pid.tmp")

	cmd, cleanup, err := PrepareCommand(t.Context(), "sh",
		[]string{"-c", fmt.Sprintf("trap '' TERM; sleep 30 & echo $! > %s && mv %s %s; wait", strconv.Quote(tmpFile), strconv.Quote(tmpFile), strconv.Quote(pidFile))},
		ExecOpts{Launch: HostLaunch("exec test")})
	testutil.FailErr(t, "prepare", err)
	defer cleanup()

	group, err := StartInOwnGroup(t.Context(), cmd)
	testutil.FailErr(t, "start owned group", err)
	helper := waitForPIDFile(t, pidFile)
	leader := cmd.Process.Pid

	err = group.abort(fmt.Errorf("native exec acknowledgment: %w", context.Canceled))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("abort error = %v, want context.Canceled", err)
	}
	waitForProcessGone(t, leader)
	waitForProcessGone(t, helper)
}

// TestOwnGroupCancellationTestsSynchronizeLaunchBeforeExitErrorAssertion enforces
// that no test in internal/exec cancels a prepared command while running
// RunInOwnGroup and asserts exec.ExitError, which races launch acknowledgment.
// Discovery root: all *_test.go files in internal/exec.
func TestOwnGroupCancellationTestsSynchronizeLaunchBeforeExitErrorAssertion(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	testutil.FailErr(t, "discover exec test files", err)
	if len(files) == 0 || !slices.Contains(files, "own_group_unix_test.go") {
		t.Fatalf("incomplete discovery root: %v", files)
	}
	fset := token.NewFileSet()
	var violations []string
	for _, path := range files {
		file, err := parser.ParseFile(fset, path, nil, 0)
		testutil.FailErr(t, "parse "+path, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || !strings.HasPrefix(fn.Name.Name, "Test") {
				continue
			}
			var callsRunInOwnGroup, hasCancelCtx, checksExitError bool
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch node := n.(type) {
				case *ast.CallExpr:
					if id, ok := node.Fun.(*ast.Ident); ok && id.Name == "RunInOwnGroup" {
						callsRunInOwnGroup = true
					}
					if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
						switch sel.Sel.Name {
						case "WithCancel", "WithCancelCause", "WithTimeout", "WithDeadline":
							hasCancelCtx = true
						}
					}
				case *ast.SelectorExpr:
					if node.Sel.Name == "ExitError" {
						checksExitError = true
					}
				}
				return true
			})
			if callsRunInOwnGroup && hasCancelCtx && checksExitError {
				violations = append(violations, fmt.Sprintf("%s:%s", path, fn.Name.Name))
			}
		}
	}
	if len(violations) > 0 {
		t.Fatalf("tests combining RunInOwnGroup, cancellable context, and ExitError must synchronize past StartInOwnGroup: %v", violations)
	}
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
