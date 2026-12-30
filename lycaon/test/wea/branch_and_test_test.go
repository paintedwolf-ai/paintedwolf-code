//go:build integration && (darwin || linux)

package wea_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/progress"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/reporting"
)

func TestBranchAndTestWorkflow(t *testing.T) {
	gittestsetup.Enable()
	f := programtest.New(t, programtest.Options{})
	ctx := t.Context()
	testutil.FailErr(t, "copy branch fixture", os.CopyFS(f.Dir, os.DirFS("testdata/branch-and-test")))
	suite := filepath.Join(f.Dir, "test_endpoint.py")
	original, err := os.ReadFile(suite)
	testutil.FailErr(t, "read generated tests", err)
	// The initially generated suite is a new, staged file; a separate user
	// change remains in the worktree throughout the exercise.
	testutil.FailErr(t, "set aside generated suite", os.Remove(suite))
	gittest.InitCommit(t, f.Dir, "Seed endpoint project")
	userBytes := "unrelated user notes\n"
	testutil.FailErr(t, "seed user edit", os.WriteFile(filepath.Join(f.Dir, "notes.txt"), []byte(userBytes), 0o600))
	run := func(source string, status int) command.ProgramOutcome {
		t.Helper()
		callCtx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		raw, err := f.Call(t, callCtx, source)
		testutil.FailErr(t, "run "+source, err)
		var result command.ProgramOutcome
		testutil.FailErr(t, "decode "+source, json.Unmarshal([]byte(raw), &result))
		if result.ProgramID == "" || result.Status != status || result.Refusal != nil {
			t.Fatalf("%s: expected exit %d, got %s", source, status, raw)
		}
		receipt, err := f.Recorder.ProjectProgram(callCtx, f.Session, result.ProgramID, 8)
		testutil.FailErr(t, "read program receipt", err)
		if receipt.ExecutedChildren == 0 || receipt.Program.State == "running" {
			t.Fatalf("unsettled command receipt: %+v", receipt.Program)
		}
		t.Logf("command %s exit=%d steps=%d", result.ProgramID, result.Status, receipt.ExecutedChildren)
		return result
	}
	git := "external -- /usr/bin/git "
	python := "external -- /usr/bin/python3 "
	run(git+"switch -c endpoint-tests", 0)
	if got := strings.TrimSpace(run(git+"branch --show-current", 0).Stdout); got != "endpoint-tests" {
		t.Fatalf("current branch = %q", got)
	}
	if got := run("external -- /bin/cat requirements.txt", 0).Stdout; !strings.Contains(got, "branch-test-api>=1,<2") {
		t.Fatalf("survey missed the project constraint: %q", got)
	}
	rows := []progress.RowSpec{{Label: "Create branch", State: progress.ProgressStateDone}, {Label: "Survey dependencies", State: progress.ProgressStateDone},
		{Label: "Repair and verify tests", State: progress.ProgressStatePending}, {Label: "Verify staged bytes", State: progress.ProgressStatePending}}
	saveProgress := func() {
		t.Helper()
		wireRows := make([]any, 0, len(rows))
		for _, row := range rows {
			wireRows = append(wireRows, map[string]any{"label": row.Label, "state": row.State})
		}
		owner := reporting.ProgressHandler(f.ProgressStore(), func(_ context.Context, id string) string { return id }, nil)
		raw, err := f.Invoke(t, ctx, "update_progress", map[string]any{"replace": wireRows}, owner)
		testutil.FailErr(t, "publish progress", err)
		var outcome struct{ Status string }
		testutil.FailErr(t, "decode progress result", json.Unmarshal([]byte(raw), &outcome))
		if outcome.Status != "updated" {
			t.Fatalf("progress update = %s", raw)
		}
	}
	saveProgress()
	testutil.FailErr(t, "write generated tests", os.WriteFile(suite, original, 0o600))
	run(git+"add -- test_endpoint.py", 0)
	run(python+"make_wheels.py", 0)
	install := python + "-m pip --isolated --disable-pip-version-check install --no-index --find-links wheels --no-cache-dir --no-compile "
	run(install+"--target unconstrained branch-test-api", 0)
	run(python+`-c 'import sys; sys.path.insert(0, "unconstrained"); from branch_test_api import API_VERSION; assert API_VERSION == "2.0"'`, 0)
	run(install+"--target deps -r requirements.txt", 0)
	testutil.FailErr(t, "gate test exit for observation", os.WriteFile(filepath.Join(f.Dir, "observe-before-exit"), nil, 0o600))
	suiteCommand := python + "-u -m unittest -v test_endpoint"
	observeFailingSuite(t, ctx, f, suiteCommand)
	partial := f.Progress(t, ctx)
	if !strings.Contains(partial, "[x] Create branch") || !strings.Contains(partial, "[x] Survey dependencies") ||
		!strings.Contains(partial, "[ ] Repair and verify tests") || !strings.Contains(partial, "[ ] Verify staged bytes") {
		t.Fatalf("interruption checkpoint misstates completed and remaining work: %q", partial)
	}
	repaired := strings.Replace(string(original), `client["Authorization"], "fixture"`, `client["Authorization"], "Bearer fixture"`, 1)
	testutil.FailErr(t, "repair assertion", os.WriteFile(suite, []byte(repaired), 0o600))
	// A failed unstage must leave its conditional successor unexecuted and
	// the previously staged bytes visible to the next decision.
	failed := run(git+"restore --staged -- absent.py && external -- /bin/rm test_endpoint.py", 1)
	staged := gittest.Run(t, f.Dir, "show", ":test_endpoint.py")
	working, err := os.ReadFile(suite)
	testutil.FailErr(t, "inspect worktree after failed unstage", err)
	if failed.ExecutedChildren != 1 || staged != string(original) || string(working) != repaired {
		t.Fatal("failed unstage did not preserve the expected index and worktree states")
	}
	passed := run(suiteCommand, 0)
	if !strings.Contains(passed.Stderr+passed.Stdout, "Ran 4 tests") || !strings.Contains(passed.Stderr+passed.Stdout, "OK") {
		t.Fatalf("full suite missing completion: %+v", passed)
	}
	rows[2].State = progress.ProgressStateDone
	saveProgress()
	run(git+"add -- test_endpoint.py", 0)
	index := gittest.Run(t, f.Dir, "rev-parse", ":test_endpoint.py")
	disk := gittest.Run(t, f.Dir, "hash-object", "test_endpoint.py")
	user, err := os.ReadFile(filepath.Join(f.Dir, "notes.txt"))
	testutil.FailErr(t, "read user edit", err)
	if index != disk || string(user) != userBytes || strings.TrimSpace(gittest.Run(t, f.Dir, "diff", "--cached", "--name-only")) != "test_endpoint.py" {
		t.Fatalf("delivery mismatch: index=%q disk=%q user=%q", index, disk, user)
	}
	rows[3].State = progress.ProgressStateDone
	saveProgress()
	t.Logf("interruption checkpoint:\n%s\nfinal progress:\n%s\nindex and worktree blob %s", partial, f.Progress(t, ctx), index)
}

func observeFailingSuite(t *testing.T, ctx context.Context, f *programtest.Fixture, source string) {
	t.Helper()
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	defer func() { f.Runtime.Clock = nil }()
	type response struct {
		raw string
		err error
	}
	reply := make(chan response, 1)
	go func() { raw, err := f.Call(t, ctx, source); reply <- response{raw, err} }()
	testutil.WaitFor(t, "foreground interval registered", func() bool { return slices.Contains(clock.TimersDue(), toolcontract.ProgramInlineWait) })
	clock.Advance(toolcontract.ProgramInlineWait)
	result := testutil.Receive(t, "read running receipt", reply)
	testutil.FailErr(t, "run suite", result.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode running receipt", json.Unmarshal([]byte(result.raw), &running))
	if running.Handle == "" {
		t.Fatalf("missing process handle: %s", result.raw)
	}
	testutil.WaitFor(t, "failed test visible before EOF", func() bool {
		snap, err := f.Background.Output.ReadCommandOutput(ctx, f.Session, running.Handle, 0)
		testutil.FailErr(t, "read running suite", err)
		var output strings.Builder
		for _, chunk := range snap.Output.Chunks {
			output.WriteString(chunk.Text)
		}
		if !snap.Output.Running {
			t.Fatalf("suite ended before failure was observed: %s", output.String())
		}
		return strings.Contains(output.String(), "test_01_authorization") && strings.Contains(output.String(), "FAIL")
	})
	testutil.FailErr(t, "release suite", os.WriteFile(filepath.Join(f.Dir, "release-output"), nil, 0o600))
	_, _, err := f.Background.Lifecycle.Wait(ctx, f.Session, running.Handle)
	testutil.FailErr(t, "await suite exit", err)
	final, err := f.Runtime.ReceiptResult(ctx, f.Session, running.ProgramID)
	testutil.FailErr(t, "read suite receipt", err)
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode suite exit", json.Unmarshal([]byte(final.Result), &outcome))
	if outcome.Status != 1 {
		t.Fatalf("expected deliberate failure, got %s", final.Result)
	}
	t.Logf("running receipt %s exposed failed test before EOF, final exit %d", running.ProgramID, outcome.Status)
}
