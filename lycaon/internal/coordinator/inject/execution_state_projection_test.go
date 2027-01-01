package inject

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/pkg/api"
)

type receiptSpec struct {
	batch, call, tool, digest, code, verdict, revision, root string
	status                                                   api.InvocationStatus
	args                                                     map[string]any
	running, changed                                         bool
	edited                                                   string
	startedAt, settledAt                                     time.Time
}

func receiptMessage(spec receiptSpec) api.Message {
	status := spec.status
	if status == "" {
		status = api.InvocationStatusCompleted
		if spec.code != "" {
			status = api.InvocationStatusRejected
		}
	}
	receipt := &api.InvocationReceipt{ID: "receipt-" + spec.call, Tool: spec.tool, ToolCallID: spec.call, ArgsDigest: spec.digest, Status: status,
		Invoked: new(status == api.InvocationStatusCompleted), SourceVerdict: spec.verdict, SourceRevision: spec.revision, SourceRootDigest: spec.root,
		StartedAt: spec.startedAt}
	if !spec.settledAt.IsZero() {
		settled := spec.settledAt
		receipt.SettledAt = &settled
	}
	if spec.code != "" {
		receipt.Failure = &api.InvocationFailure{Code: spec.code}
	}
	result := &api.ToolResult{Tool: spec.tool, ToolCallID: spec.call, AssistantMessageID: spec.batch, Invocation: receipt, ToolArgs: spec.args, FilesChanged: new(spec.changed || spec.edited != "")}
	if spec.edited != "" {
		result.FileEdits = []api.FileEditSnapshot{{Path: spec.edited, After: "changed"}}
	}
	if spec.running {
		result.Process = &api.ToolProcessHandle{Handle: "job", Running: true}
	}
	return api.Message{Role: api.MessageRoleTool, ToolResult: result}
}

// settledBatches returns n unrelated successful read batches.
func settledBatches(prefix string, n int) []api.Message {
	var out []api.Message
	for i := range n {
		id := fmt.Sprintf("%s-%d", prefix, i)
		out = append(out, receiptMessage(receiptSpec{batch: id, call: "call-" + id, tool: "read", digest: id}))
	}
	return out
}

func rejectedWrite(call, path string) api.Message {
	return receiptMessage(receiptSpec{batch: "batch-" + call, call: call, tool: "write", digest: "digest-" + call, code: "EDIT_OLD_STRING_NOT_FOUND", args: map[string]any{"path": path}})
}

func rowCalls(rows []executionStateRow) []string {
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		out = append(out, row.CallID)
	}
	return out
}

func sameCalls(rows []executionStateRow, want ...string) bool {
	got := rowCalls(rows)
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func retiredState(p executionStateProjection, call string) (reminderState, bool) {
	for _, row := range p.Retired {
		if row.CallID == call {
			return row.State, true
		}
	}
	return reminderLive, false
}

func TestReminderAgesAndExpiry_ACEXEC03(t *testing.T) {
	for age := range MaxRejectedOperationStepAge + 2 {
		t.Run(fmt.Sprintf("age %d", age), func(t *testing.T) {
			history := append([]api.Message{rejectedWrite("failed", "a.go")}, settledBatches("later", age)...)
			before, _ := json.Marshal(history)
			got := projectExecutionState(t.Context(), history, ExecutionStateScope{})
			if age < MaxRejectedOperationStepAge {
				if !sameCalls(got.Operations, "failed") || got.Operations[0].Age != age {
					t.Fatalf("live row at age %d: %+v", age, got.Operations)
				}
				if vars := executionStateVars(t.Context(), history, ExecutionStateScope{}); vars == nil {
					t.Fatal("live reminder produced no block")
				}
			} else {
				if len(got.Operations) != 0 || got.OperationsOmitted != 0 {
					t.Fatalf("expired row stayed: %+v", got)
				}
				if state, ok := retiredState(got, "failed"); !ok || state != reminderExpired {
					t.Fatalf("expiry not recorded as expired: %+v", got.Retired)
				}
				if vars := executionStateVars(t.Context(), history, ExecutionStateScope{}); vars != nil {
					t.Fatalf("expired reminder still rendered: %#v", vars)
				}
			}
			after, _ := json.Marshal(history)
			if string(before) != string(after) {
				t.Fatal("projection changed the durable receipts")
			}
		})
	}
}

func TestFailedExecutionAgesLikeRejectedOperation_ACEXEC03(t *testing.T) {
	failed := receiptMessage(receiptSpec{batch: "start", call: "failed", tool: "command", digest: "commit", verdict: api.SourceVerdictFailed})
	for age := range MaxRejectedOperationStepAge + 1 {
		got := projectExecutionState(t.Context(), append([]api.Message{failed}, settledBatches("later", age)...), ExecutionStateScope{})
		if live := age < MaxRejectedOperationStepAge; got.Recovery != live || (len(got.Executions) == 1) != live {
			t.Fatalf("age %d: recovery=%v rows=%v", age, got.Recovery, rowCalls(got.Executions))
		}
	}
}

func TestBatchCountsOnceAndPollsDoNotAge_ACEXEC03(t *testing.T) {
	failed := rejectedWrite("failed", "a.go")
	var parallel []api.Message
	for i := range 6 {
		spec := receiptSpec{batch: "mixed", call: fmt.Sprintf("mixed-%d", i), tool: "read", digest: fmt.Sprint(i)}
		if i%2 == 0 {
			spec.code = "READ_FAILED"
		}
		parallel = append(parallel, receiptMessage(spec))
	}
	poll := func(batch, tool string) api.Message {
		return receiptMessage(receiptSpec{batch: batch, call: "call-" + batch, tool: tool, digest: batch})
	}
	cases := []struct {
		name  string
		later []api.Message
		age   int
	}{
		{"parallel mixed batch counts once", parallel, 1},
		{"rejected batch still counts", []api.Message{rejectedWrite("other", "b.go")}, 1},
		{"command output", []api.Message{poll("p1", "command_output")}, 0},
		{"terminal read", []api.Message{poll("p2", "terminal_read")}, 0},
		{"terminal snapshot", []api.Message{poll("p3", "terminal_snapshot")}, 0},
		{"wait", []api.Message{poll("p5", "wait")}, 0},
		{"poll plus action counts", []api.Message{poll("p6", "command_output"), poll("p6", "read")}, 1},
		{"returned while running", []api.Message{receiptMessage(receiptSpec{batch: "live", call: "live", tool: "command", digest: "live", running: true})}, 0},
		{"unsettled receipt", []api.Message{receiptMessage(receiptSpec{batch: "open", call: "open", tool: "read", digest: "open", status: api.InvocationStatusRunning})}, 0},
		{"many polls between batches", append(append(settledBatches("x", 1), poll("p7", "command_output"), poll("p8", "command_output")), settledBatches("y", 1)...), 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := projectExecutionState(t.Context(), append([]api.Message{failed}, tc.later...), ExecutionStateScope{})
			if len(got.Operations) == 0 || got.Operations[0].CallID != "failed" || got.Operations[0].Age != tc.age {
				t.Fatalf("want age %d: %+v", tc.age, got.Operations)
			}
		})
	}
}

func TestRepeatedRejectionRefreshesItsOwnReminder_ACEXEC03(t *testing.T) {
	first := receiptMessage(receiptSpec{batch: "one", call: "first", tool: "write", digest: "same", code: "EDIT_OLD_STRING_NOT_FOUND", args: map[string]any{"path": "a.go"}})
	repeat := receiptMessage(receiptSpec{batch: "four", call: "repeat", tool: "write", digest: "same", code: "EDIT_OLD_STRING_NOT_FOUND", args: map[string]any{"path": "a.go"}})
	older := receiptMessage(receiptSpec{batch: "one", call: "older", tool: "write", digest: "other", code: "EDIT_OLD_STRING_NOT_FOUND", args: map[string]any{"path": "b.go"}})
	history := append([]api.Message{older, first}, settledBatches("mid", 2)...)
	history = append(history, repeat)
	got := projectExecutionState(t.Context(), history, ExecutionStateScope{})
	if !sameCalls(got.Operations, "older", "repeat") || got.Operations[1].Age != 0 || got.Operations[0].Age != 3 {
		t.Fatalf("repeat did not refresh only its own row: %+v", got.Operations)
	}
	if first.ToolResult.Invocation.Status != api.InvocationStatusRejected {
		t.Fatal("refresh altered the original outcome")
	}
	got = projectExecutionState(t.Context(), append(history, settledBatches("end", 1)...), ExecutionStateScope{})
	if !sameCalls(got.Operations, "repeat") {
		t.Fatalf("continued activity did not age the older reminder: %+v", got.Operations)
	}
}

func TestOmittedCountsLiveRowsOnly_PS06(t *testing.T) {
	var history []api.Message
	history = append(history, rejectedWrite("expired", "0.go"))
	history = append(history, settledBatches("gap", 3)...)
	for i := 1; i <= 5; i++ {
		history = append(history, receiptMessage(receiptSpec{batch: "burst", call: fmt.Sprintf("live-%d", i), tool: "write", digest: fmt.Sprint(i), code: "EDIT_OLD_STRING_NOT_FOUND", args: map[string]any{"path": fmt.Sprintf("%d.go", i)}}))
	}
	got := projectExecutionState(t.Context(), history, ExecutionStateScope{})
	if !sameCalls(got.Operations, "live-3", "live-4", "live-5") || got.OperationsOmitted != 2 {
		t.Fatalf("rows=%v omitted=%d", rowCalls(got.Operations), got.OperationsOmitted)
	}
	if state, _ := retiredState(got, "expired"); state != reminderExpired {
		t.Fatalf("expired row counted live: %+v", got.Retired)
	}
}

func TestOnlyLinkedEvidenceResolves_ACEXEC01(t *testing.T) {
	first, second := rejectedWrite("first", "a.go"), rejectedWrite("second", "b.go")
	changed := receiptMessage(receiptSpec{batch: "fix", call: "fix", tool: "restore_version", digest: "different", edited: "a.go"})
	got := projectExecutionState(t.Context(), []api.Message{first, second, changed}, ExecutionStateScope{})
	if !sameCalls(got.Operations, "second") {
		t.Fatalf("changed arguments on the linked path should resolve only that row: %v", rowCalls(got.Operations))
	}
	if state, ok := retiredState(got, "first"); !ok || state != reminderResolved {
		t.Fatalf("resolved row not distinguished from expiry: %+v", got.Retired)
	}

	baseTime := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return baseTime.Add(time.Duration(sec) * time.Second) }
	checkAt := func(call string, status api.InvocationStatus, code, verdict, revision, root, command, cwd string, startSec, settleSec int) api.Message {
		var started, settled time.Time
		if startSec >= 0 {
			started = at(startSec)
		}
		if settleSec >= 0 {
			settled = at(settleSec)
		}
		return receiptMessage(receiptSpec{batch: "batch-" + call, call: call, tool: "verify", digest: "digest-" + call, status: status, code: code, verdict: verdict, revision: revision, root: root,
			args: map[string]any{"command": command, "cwd": cwd}, startedAt: started, settledAt: settled})
	}
	failing := checkAt("failing", api.InvocationStatusCompleted, "", api.SourceVerdictFailed, "sha256:fail", "root", "project-check", ".", 1, 2)
	cases := []struct {
		name     string
		later    []api.Message
		resolved bool
	}{
		{"same check root started after failure settled", []api.Message{checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "project-check", ".", 3, 4)}, true},
		{"same check after a settled file change", []api.Message{
			receiptMessage(receiptSpec{batch: "w", call: "w", tool: "write", digest: "w", changed: true, revision: "boot:2", root: "root", args: map[string]any{"path": "a.go"}, startedAt: at(3), settledAt: at(4)}),
			checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass2", "root", "project-check", ".", 5, 6),
		}, true},
		{"different command", []api.Message{checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "other-check", ".", 3, 4)}, false},
		{"different cwd", []api.Message{checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "project-check", "sub", 3, 4)}, false},
		{"different root", []api.Message{checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "elsewhere", "project-check", ".", 3, 4)}, false},
		{"pass started before file change settled", []api.Message{
			receiptMessage(receiptSpec{batch: "w", call: "w", tool: "write", digest: "w", changed: true, revision: "boot:2", root: "root", args: map[string]any{"path": "a.go"}, startedAt: at(3), settledAt: at(6)}),
			checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "project-check", ".", 5, 7),
		}, false},
		{"pass started before a command's landed change, whose later stage was refused", []api.Message{
			receiptMessage(receiptSpec{batch: "c", call: "c", tool: "command", digest: "c", changed: true, code: "COMMAND_NOT_FOUND", args: map[string]any{"command": "mv a.go b.go && missing"}, startedAt: at(3), settledAt: at(6)}),
			checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "project-check", ".", 5, 7),
		}, false},
		{"missing start time does not clear", []api.Message{checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "project-check", ".", -1, 4)}, false},
		{"failed again", []api.Message{checkAt("pass", "", "", api.SourceVerdictFailed, "sha256:fail2", "root", "project-check", ".", 3, 4)}, false},
		{"plain command with a passing verdict", []api.Message{receiptMessage(receiptSpec{batch: "c", call: "c", tool: "command", digest: "c", verdict: api.SourceVerdictPassed, revision: "sha256:pass", root: "root", args: map[string]any{"command": "project-check", "cwd": "."}, startedAt: at(3), settledAt: at(4)})}, false},
	}
	lost := receiptMessage(receiptSpec{batch: "l", call: "l", tool: "command", digest: "l", args: map[string]any{"command": "mv a.go b.go"}, startedAt: at(3), settledAt: at(6)})
	lost.ToolResult.FilesChanged, lost.ToolResult.FilesChangedUnknown = nil, true
	cases = append(cases, struct {
		name     string
		later    []api.Message
		resolved bool
	}{"pass started before a call ended whose changes are not known", []api.Message{
		lost, checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "project-check", ".", 5, 7),
	}, false})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := projectExecutionState(t.Context(), append([]api.Message{failing}, tc.later...), ExecutionStateScope{Check: "project-check"})
			state, ok := retiredState(got, "failing")
			if resolved := ok && state == reminderResolved; resolved != tc.resolved {
				t.Fatalf("resolved=%v want %v: %+v", resolved, tc.resolved, got)
			}
			if tc.resolved && got.Recovery {
				t.Fatal("resolved failure kept the block alive")
			}
		})
	}

	t.Run("declared check runs through an empty verify command", func(t *testing.T) {
		pass := checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "", ".", 3, 4)
		got := projectExecutionState(t.Context(), []api.Message{failing, pass}, ExecutionStateScope{Check: "project-check"})
		if got.Recovery {
			t.Fatalf("declared check did not link: %+v", got)
		}
	})
	t.Run("later change and restart do not bring a resolved row back", func(t *testing.T) {
		pass := checkAt("pass", "", "", api.SourceVerdictPassed, "sha256:pass", "root", "project-check", ".", 3, 4)
		restarted := receiptMessage(receiptSpec{batch: "after", call: "after", tool: "write", digest: "after", changed: true, revision: "other-boot:1", root: "root", args: map[string]any{"path": "a.go"}, startedAt: at(5), settledAt: at(6)})
		got := projectExecutionState(t.Context(), []api.Message{failing, pass, restarted}, ExecutionStateScope{Check: "project-check"})
		if got.Recovery {
			t.Fatalf("resolved reminder returned: %+v", got)
		}
	})
	t.Run("identical retry resolves", func(t *testing.T) {
		rejected := receiptMessage(receiptSpec{batch: "a", call: "a", tool: "command", digest: "same", code: "COMMAND_NOT_FOUND"})
		retry := receiptMessage(receiptSpec{batch: "b", call: "b", tool: "command", digest: "same", verdict: api.SourceVerdictPassed})
		if got := projectExecutionState(t.Context(), []api.Message{rejected, retry}, ExecutionStateScope{}); got.Recovery {
			t.Fatalf("identical retry left the reminder: %+v", got)
		}
	})
}

func TestUnrelatedSuccessNeverProvesRecovery_ACEXEC02(t *testing.T) {
	cmd := func(batch, digest string, verdict string, command, cwd string) api.Message {
		return receiptMessage(receiptSpec{batch: batch, call: batch, tool: "command", digest: digest, verdict: verdict, revision: "boot:1", root: "root", args: map[string]any{"command": command, "cwd": cwd}})
	}
	cases := []struct {
		name              string
		failed, succeeded string
	}{
		{"commit then status", "git commit -m change", "git status"},
		{"tests then task listing", "./task test", "./task --list"},
		{"git -C form", "git -C sub commit -m change", "git -C sub status"},
		{"wrapper form", "bash -c 'git commit -m change'", "bash -c 'git status'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			history := []api.Message{cmd("failed", "f", api.SourceVerdictFailed, tc.failed, "."), cmd("ok", "o", api.SourceVerdictPassed, tc.succeeded, ".")}
			for age := 1; age <= MaxRejectedOperationStepAge; age++ {
				got := projectExecutionState(t.Context(), history, ExecutionStateScope{})
				live := age < MaxRejectedOperationStepAge
				if got.Recovery != live {
					t.Fatalf("age %d: recovery=%v", age, got.Recovery)
				}
				if _, resolved := retiredState(got, "failed"); resolved != !live {
					t.Fatalf("age %d: retired=%+v", age, got.Retired)
				}
				if live && (got.Executions[0].CallID != "failed" || got.Executions[0].Age != age) {
					t.Fatalf("age %d: failed receipt hidden or misaged: %+v", age, got.Executions)
				}
				history = append(history, cmd(fmt.Sprintf("ok-%d", age), fmt.Sprintf("o-%d", age), api.SourceVerdictPassed, tc.succeeded, "."))
			}
		})
	}
	t.Run("unrelated successful change keeps a pathless rejection", func(t *testing.T) {
		pathless := receiptMessage(receiptSpec{batch: "a", call: "a", tool: "write", digest: "a", code: "TOOL_ARGS_INVALID"})
		other := receiptMessage(receiptSpec{batch: "b", call: "b", tool: "write", digest: "b", args: map[string]any{"path": "other.go"}})
		if got := projectExecutionState(t.Context(), []api.Message{pathless, other}, ExecutionStateScope{}); !sameCalls(got.Operations, "a") {
			t.Fatalf("unrelated change resolved a pathless rejection: %+v", got.Operations)
		}
	})
}

func TestExecutionRowCapKeepsLiveFailures_ACEXEC02(t *testing.T) {
	history := []api.Message{receiptMessage(receiptSpec{batch: "failed", call: "failed", tool: "command", digest: "f", verdict: api.SourceVerdictFailed})}
	for i := range 3 {
		id := fmt.Sprintf("ok-%d", i)
		history = append(history, receiptMessage(receiptSpec{batch: id, call: id, tool: "command", digest: id, verdict: api.SourceVerdictPassed}))
	}
	got := projectExecutionState(t.Context(), history, ExecutionStateScope{})
	if !sameCalls(got.Executions, "failed", "ok-1", "ok-2") || got.ExecutionsOmitted != 1 || !got.Recovery {
		t.Fatalf("cap hid a live failure: %v omitted=%d", rowCalls(got.Executions), got.ExecutionsOmitted)
	}
}

func TestPollVerdictsSayNothingWithoutOne(t *testing.T) {
	rejected := receiptMessage(receiptSpec{batch: "a", call: "a", tool: "command", digest: "a", code: "COMMAND_NOT_FOUND"})
	silent := receiptMessage(receiptSpec{batch: "p", call: "p", tool: "command_output", digest: "p", code: "NOT_FOUND"})
	got := projectExecutionState(t.Context(), []api.Message{silent}, ExecutionStateScope{})
	if got.Recovery {
		t.Fatalf("poll without a verdict raised a reminder: %+v", got)
	}
	passed := receiptMessage(receiptSpec{batch: "q", call: "q", tool: "command_output", digest: "q", verdict: api.SourceVerdictPassed})
	if got := projectExecutionState(t.Context(), []api.Message{rejected, passed}, ExecutionStateScope{}); !got.Recovery {
		t.Fatalf("unlinked poll verdict resolved a failure: %+v", got)
	}
	failedPoll := receiptMessage(receiptSpec{batch: "r", call: "r", tool: "command_output", digest: "r", verdict: api.SourceVerdictFailed})
	if got := projectExecutionState(t.Context(), []api.Message{failedPoll}, ExecutionStateScope{}); !got.Recovery {
		t.Fatalf("failed poll verdict was ignored: %+v", got)
	}
}

func TestRejectedCommandRepairedByCompletedExecutionResolves(t *testing.T) {
	rawCmd := `echo -e "easy\n0\n4\n1\n7\n2" | python3 tic_tac_toe.py`
	firstReject := receiptMessage(receiptSpec{
		batch: "a", call: "a", tool: "command", digest: "d1",
		code: "SANDBOX_CONTROL_PLANE_DENIED",
		args: map[string]any{"command": rawCmd, "snapshot_capture": map[string]any{}},
	})
	secondReject := receiptMessage(receiptSpec{
		batch: "b", call: "b", tool: "command", digest: "d2",
		code: "COMMAND_NOT_ARGV",
		args: map[string]any{"command": rawCmd, "terminal_capture": map[string]any{}},
	})
	mid := projectExecutionState(t.Context(), []api.Message{firstReject, secondReject}, ExecutionStateScope{})
	if !sameCalls(mid.Executions, "b") || !mid.Recovery {
		t.Fatalf("repeated command rejection was not refreshed: %+v", mid.Executions)
	}
	// Only a completed run of the same command resolves the rejection; one that
	// merely embeds its text is a different command.
	for _, later := range []string{rawCmd, "sh -c '" + rawCmd + "'", rawCmd + " && rm -rf build"} {
		repaired := receiptMessage(receiptSpec{
			batch: "c", call: "c", tool: "command", digest: "d3",
			verdict: api.SourceVerdictPassed,
			args:    map[string]any{"command": later},
		})
		got := projectExecutionState(t.Context(), []api.Message{firstReject, secondReject, repaired}, ExecutionStateScope{})
		resolves := later == rawCmd
		if got.Recovery == resolves {
			t.Fatalf("later %q: recovery %v (%+v)", later, got.Recovery, got)
		}
		if state, ok := retiredState(got, "b"); resolves && (!ok || state != reminderResolved) {
			t.Fatalf("later %q: retired state = %q, ok=%v; want resolved (%+v)", later, state, ok, got.Retired)
		}
	}
}

func TestRejectedCommandProgramProjectsRejectionAndChecklistPrerequisite(t *testing.T) {
	rejectedCmd := receiptMessage(receiptSpec{
		batch:  "b1",
		call:   "cmd-1",
		tool:   "command",
		digest: "mkdir-game",
		status: api.InvocationStatusCompleted,
		args:   map[string]any{"command": "mkdir -p tic-tac-toe"},
	})
	rejectedCmd.ToolResult.CommandProgram = &api.CommandProgramReceipt{
		ID:              "prog-1",
		ParentReceiptID: rejectedCmd.ToolResult.Invocation.ID,
		State:           api.CommandProgramStateRejected,
		StopCode:        "PROGRESS_MISSING",
	}

	got := projectExecutionState(t.Context(), []api.Message{rejectedCmd}, ExecutionStateScope{})
	if !got.Recovery || len(got.Operations) != 1 || got.Operations[0].Status != string(api.InvocationStatusRejected) || got.Operations[0].Code != "PROGRESS_MISSING" || got.Operations[0].wasInvoked() || got.Operations[0].Command != `"mkdir -p tic-tac-toe"` {
		t.Fatalf("expected pre-execution rejected command program in operations and recovery: %+v", got)
	}
	if len(got.Executions) != 1 || got.Executions[0].Status != string(api.InvocationStatusRejected) || got.Executions[0].Code != "PROGRESS_MISSING" || got.Executions[0].wasInvoked() {
		t.Fatalf("expected pre-execution rejected command program in executions: %+v", got.Executions)
	}

	progressDone := receiptMessage(receiptSpec{
		batch:  "b2",
		call:   "prog-call",
		tool:   "command",
		digest: "plan-1",
		status: api.InvocationStatusCompleted,
	})
	progressDone.ToolResult.RecordsChanged = []string{"plan"}
	gotAfterProgress := projectExecutionState(t.Context(), []api.Message{rejectedCmd, progressDone}, ExecutionStateScope{})
	if len(gotAfterProgress.Operations) != 1 || !gotAfterProgress.Operations[0].RecordAfter {
		t.Fatalf("expected RecordAfter=true after a change of the plan: %+v", gotAfterProgress.Operations)
	}

	retryCmd := receiptMessage(receiptSpec{
		batch:   "b3",
		call:    "cmd-2",
		tool:    "command",
		digest:  "mkdir-game",
		status:  api.InvocationStatusCompleted,
		verdict: api.SourceVerdictPassed,
		args:    map[string]any{"command": "mkdir -p tic-tac-toe"},
	})
	gotAfterRetry := projectExecutionState(t.Context(), []api.Message{rejectedCmd, progressDone, retryCmd}, ExecutionStateScope{})
	if len(gotAfterRetry.Operations) != 0 || gotAfterRetry.Recovery {
		t.Fatalf("expected identical command retry to resolve rejected command program: %+v", gotAfterRetry)
	}

	heredoc := "cat <<'EOF' > run_game_capture.py\n" + strings.Repeat("print('line')\n", 30) + "EOF"
	oversizeReject := receiptMessage(receiptSpec{
		batch:  "b4",
		call:   "cmd-3",
		tool:   "command",
		digest: "heredoc-1",
		status: api.InvocationStatusCompleted,
		args:   map[string]any{"command": heredoc},
	})
	oversizeReject.ToolResult.CommandProgram = &api.CommandProgramReceipt{
		ID:              "prog-2",
		ParentReceiptID: oversizeReject.ToolResult.Invocation.ID,
		State:           api.CommandProgramStateRejected,
		StopCode:        "PROGRESS_MISSING",
		Activities: []api.CommandActivity{{
			Subject: "cat <<EOF ... > run_game_capture.py",
		}},
	}
	gotOversize := projectExecutionState(t.Context(), []api.Message{oversizeReject}, ExecutionStateScope{})
	wantSubject := quotedExecutionValue("cat <<EOF ... > run_game_capture.py")
	if len(gotOversize.Operations) != 1 || gotOversize.Operations[0].Command != wantSubject || gotOversize.Operations[0].wasInvoked() {
		t.Fatalf("expected activity subject fallback on oversize rejected command: %+v", gotOversize.Operations)
	}
	oversizeRetry := receiptMessage(receiptSpec{
		batch:   "b5",
		call:    "cmd-4",
		tool:    "command",
		digest:  "heredoc-2",
		status:  api.InvocationStatusCompleted,
		verdict: api.SourceVerdictPassed,
		args:    map[string]any{"command": heredoc},
	})
	oversizeRetry.ToolResult.CommandProgram = &api.CommandProgramReceipt{
		ID:              "prog-3",
		ParentReceiptID: oversizeRetry.ToolResult.Invocation.ID,
		State:           api.CommandProgramStateCompleted,
		Activities: []api.CommandActivity{{
			Subject:          "cat <<EOF ... > run_game_capture.py",
			CompletedEffects: 1,
		}},
	}
	gotAfterOversizeRetry := projectExecutionState(t.Context(), []api.Message{oversizeReject, progressDone, oversizeRetry}, ExecutionStateScope{})
	if len(gotAfterOversizeRetry.Operations) != 0 || gotAfterOversizeRetry.Recovery {
		t.Fatalf("expected matching activity subject retry to resolve oversize rejected command: %+v", gotAfterOversizeRetry)
	}
}

func TestRejectedProgramKeepsReceiptInvocationFact(t *testing.T) {
	for _, invoked := range []bool{true, false} {
		result := &api.ToolResult{
			Tool: "command",
			Invocation: &api.InvocationReceipt{ID: "bound", Tool: "command", Status: api.InvocationStatusRejected, Invoked: new(invoked),
				Failure: &api.InvocationFailure{Code: "COMMAND_OPTION_UNSUPPORTED"}},
			CommandProgram: &api.CommandProgramReceipt{ID: "program", ParentReceiptID: "bound", State: "rejected", StopCode: "COMMAND_OPTION_UNSUPPORTED"},
		}
		row := newExecutionStateRow(t.Context(), result, 0, ExecutionStateScope{})
		if row.wasInvoked() != invoked || row.Status != string(api.InvocationStatusRejected) || row.Code != "COMMAND_OPTION_UNSUPPORTED" {
			t.Fatalf("execution reminder changed the invocation fact: %+v", row)
		}
	}
}

func TestPythonRetryWithDifferentPurposeClearsEarlierFailure(t *testing.T) {
	argsA := map[string]any{"code": "print(1)", "purpose": "First attempt"}
	argsB := map[string]any{"code": "print(1)", "purpose": "Retry with reworded purpose"}
	digestA, err := invocation.ToolArgsDigest("python", argsA)
	if err != nil {
		t.Fatalf("ToolArgsDigest(A): %v", err)
	}
	digestB, err := invocation.ToolArgsDigest("python", argsB)
	if err != nil {
		t.Fatalf("ToolArgsDigest(B): %v", err)
	}
	if digestA != digestB {
		t.Fatalf("python digests diverged on purpose: %s != %s", digestA, digestB)
	}

	failed := receiptMessage(receiptSpec{
		batch:  "b1",
		call:   "py-fail",
		tool:   "python",
		digest: digestA,
		status: api.InvocationStatusRejected,
		code:   "PROGRESS_MISSING",
		args:   argsA,
	})
	before := projectExecutionState(t.Context(), []api.Message{failed}, ExecutionStateScope{})
	if !sameCalls(before.Operations, "py-fail") {
		t.Fatalf("expected live failure reminder before retry, got %+v", before)
	}

	succeeded := receiptMessage(receiptSpec{
		batch:  "b2",
		call:   "py-retry",
		tool:   "python",
		digest: digestB,
		status: api.InvocationStatusCompleted,
		args:   argsB,
	})
	after := projectExecutionState(t.Context(), []api.Message{failed, succeeded}, ExecutionStateScope{})
	if len(after.Operations) != 0 || after.Recovery {
		t.Fatalf("expected successful retry under different purpose to clear earlier failure, got %+v", after)
	}
	if state, ok := retiredState(after, "py-fail"); !ok || state != reminderResolved {
		t.Fatalf("expected py-fail retired as resolved, got (%v, %v)", state, ok)
	}
}

func TestPassStartedBeforeFailureSettledDoesNotResolveCheckWithSameArgsDigest(t *testing.T) {
	args := map[string]any{"command": "go test ./... | verify", "cwd": "repo"}
	digest, err := invocation.ToolArgsDigest("command", args)
	if err != nil {
		t.Fatalf("ToolArgsDigest: %v", err)
	}
	base := time.Date(2026, 6, 1, 13, 0, 0, 0, time.UTC)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }

	failed := receiptMessage(receiptSpec{
		batch:     "b1",
		call:      "check-fail",
		tool:      "command",
		digest:    digest,
		status:    api.InvocationStatusCompleted,
		verdict:   api.SourceVerdictFailed,
		revision:  "sha256:fail",
		root:      "root-a",
		args:      args,
		startedAt: at(1),
		settledAt: at(5),
	})
	earlyPass := receiptMessage(receiptSpec{
		batch:     "b2",
		call:      "check-early-pass",
		tool:      "command",
		digest:    digest,
		status:    api.InvocationStatusCompleted,
		verdict:   api.SourceVerdictPassed,
		revision:  "sha256:pass",
		root:      "root-a",
		args:      args,
		startedAt: at(3),
		settledAt: at(6),
	})

	afterEarly := projectExecutionState(t.Context(), []api.Message{failed, earlyPass}, ExecutionStateScope{})
	if !afterEarly.Recovery {
		t.Fatalf("pass started before failure settled cleared failed check: %+v", afterEarly)
	}
	if state, ok := retiredState(afterEarly, "check-fail"); ok && state == reminderResolved {
		t.Fatalf("check-fail was resolved by pass started before it settled: %+v", afterEarly.Retired)
	}

	wrongRootPass := receiptMessage(receiptSpec{
		batch:     "b3",
		call:      "check-other-root-pass",
		tool:      "command",
		digest:    digest,
		status:    api.InvocationStatusCompleted,
		verdict:   api.SourceVerdictPassed,
		revision:  "sha256:pass",
		root:      "root-b",
		args:      args,
		startedAt: at(6),
		settledAt: at(7),
	})
	afterWrongRoot := projectExecutionState(t.Context(), []api.Message{failed, wrongRootPass}, ExecutionStateScope{})
	if !afterWrongRoot.Recovery {
		t.Fatalf("different-root pass cleared failed check: %+v", afterWrongRoot)
	}

	matchingPass := receiptMessage(receiptSpec{
		batch:     "b4",
		call:      "check-matching-pass",
		tool:      "command",
		digest:    digest,
		status:    api.InvocationStatusCompleted,
		verdict:   api.SourceVerdictPassed,
		revision:  "sha256:pass",
		root:      "root-a",
		args:      args,
		startedAt: at(6),
		settledAt: at(7),
	})
	afterMatch := projectExecutionState(t.Context(), []api.Message{failed, matchingPass}, ExecutionStateScope{})
	if afterMatch.Recovery {
		t.Fatalf("pass started after failure settled on same root did not clear failed check: %+v", afterMatch)
	}
	if state, ok := retiredState(afterMatch, "check-fail"); !ok || state != reminderResolved {
		t.Fatalf("expected check-fail resolved on matching pass, got (%v, %v)", state, ok)
	}
}

func TestDifferentLongScriptsWithSameFirstActivityDoNotRetireEachOther(t *testing.T) {
	scriptA := "cat <<'EOF' > run_capture.py\n" + strings.Repeat("print('alpha')\n", 40) + "EOF\npython3 run_capture.py --alpha"
	scriptB := "cat <<'EOF' > run_capture.py\n" + strings.Repeat("print('beta')\n", 40) + "EOF\npython3 run_capture.py --beta"
	argsA := map[string]any{"command": scriptA, "cwd": "repo"}
	argsB := map[string]any{"command": scriptB, "cwd": "repo"}
	digestA, err := invocation.ToolArgsDigest("command", argsA)
	if err != nil {
		t.Fatalf("ToolArgsDigest(A): %v", err)
	}
	digestB, err := invocation.ToolArgsDigest("command", argsB)
	if err != nil {
		t.Fatalf("ToolArgsDigest(B): %v", err)
	}
	if digestA == digestB {
		t.Fatalf("distinct scripts produced identical digest: %s", digestA)
	}

	rejectedA := receiptMessage(receiptSpec{
		batch:  "b1",
		call:   "script-a-reject",
		tool:   "command",
		digest: digestA,
		status: api.InvocationStatusRejected,
		code:   "PROGRESS_MISSING",
		args:   argsA,
	})
	rejectedA.ToolResult.CommandProgram = &api.CommandProgramReceipt{
		ID:              "prog-a",
		ParentReceiptID: rejectedA.ToolResult.Invocation.ID,
		State:           api.CommandProgramStateRejected,
		StopCode:        "PROGRESS_MISSING",
		Activities:      []api.CommandActivity{{Subject: "cat <<EOF ... > run_capture.py"}},
	}

	completedB := receiptMessage(receiptSpec{
		batch:   "b2",
		call:    "script-b-ok",
		tool:    "command",
		digest:  digestB,
		status:  api.InvocationStatusCompleted,
		verdict: api.SourceVerdictPassed,
		args:    argsB,
	})
	completedB.ToolResult.CommandProgram = &api.CommandProgramReceipt{
		ID:              "prog-b",
		ParentReceiptID: completedB.ToolResult.Invocation.ID,
		State:           api.CommandProgramStateCompleted,
		Activities:      []api.CommandActivity{{Subject: "cat <<EOF ... > run_capture.py", CompletedEffects: 1}},
	}

	got := projectExecutionState(t.Context(), []api.Message{rejectedA, completedB}, ExecutionStateScope{})
	if !sameCalls(got.Operations, "script-a-reject") {
		t.Fatalf("different long script sharing first activity retired earlier rejection: ops=%+v retired=%+v", got.Operations, got.Retired)
	}
}
