package loopwake

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
)

// recordDeliveries captures each resumed wait's winner.
func recordDeliveries(loop *LoopEngine) func() []awaitstore.Condition {
	var mu sync.Mutex
	var winners []awaitstore.Condition
	deps := loopDepsSnapshotForTest(loop)
	deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		if err := delivery.Admitted(); err != nil {
			return nil, err
		}
		mu.Lock()
		winners = append(winners, delivery.Condition)
		mu.Unlock()
		return &promptresult.Result{}, nil
	}
	loop.SetDeps(deps)
	return func() []awaitstore.Condition {
		mu.Lock()
		defer mu.Unlock()
		return append([]awaitstore.Condition(nil), winners...)
	}
}

func TestRefusalEndsTheProcessWaitWithItsReport(t *testing.T) {
	loop, _, reg := completionWaitFixture(t)
	delivered := recordDeliveries(loop)
	_, err := reg.Run(t.Context(), "wait", completionWaitArgs(), tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s1",
		ProjectID: testdbseed.DefaultProjectID}})
	testutil.FailErr(t, "park process wait", err)

	loop.Nudges.NudgeProcessRefused(t.Context(), "s1", "unrelated", anchor.Envelope{CommandRefusal: func(context.Context) string { return "other job" }})
	if !loop.Waits.IsSleeping("s1") {
		t.Fatal("another job's refusal ended the wait")
	}
	report := "handle=command-1 state=running\nsandbox_refusals:\n- network-bind /tmp/u.sock (limactl) count=1 recovery=host_execution"
	loop.Nudges.NudgeProcessRefused(t.Context(), "s1", "command-1", anchor.Envelope{CommandRefusal: func(context.Context) string { return report }})
	testutil.WaitFor(t, "the refusal report is delivered", func() bool { return len(delivered()) == 1 })
	loop.Turns.WaitForAsyncTurns(t.Context())
	winner := delivered()[0]
	if winner.Outcome != awaitstore.OutcomeRunning || winner.Report != report || winner.Handles[0] != "command-1" {
		t.Fatalf("refusal winner = %+v", winner)
	}
	if loop.Waits.IsSleeping("s1") {
		t.Fatal("refusal left the agent sleeping")
	}
}

func TestCompletionWakeCarriesTheCompletionReport(t *testing.T) {
	loop, _, reg := completionWaitFixture(t)
	delivered := recordDeliveries(loop)
	_, err := reg.Run(t.Context(), "wait", completionWaitArgs(), tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s1",
		ProjectID: testdbseed.DefaultProjectID}})
	testutil.FailErr(t, "park process wait", err)
	report := "handle=command-1 termination=timed_out exit_code=-1"
	loop.Nudges.NudgeProcessFinished(t.Context(), "s1", "command-1", anchor.Envelope{CommandCompletionDigest: report})
	testutil.WaitFor(t, "the completion report is delivered", func() bool { return len(delivered()) == 1 })
	loop.Turns.WaitForAsyncTurns(t.Context())
	if winner := delivered()[0]; winner.Outcome != "satisfied" || winner.Report != report {
		t.Fatalf("completion winner = %+v", winner)
	}
}

func TestReconciliationWaitsForThePublishedCompletion(t *testing.T) {
	loop, store, reg := completionWaitFixture(t)
	deps := loopDepsSnapshotForTest(loop)
	var published atomic.Bool
	deps.ProcessState = func(string, string) (bool, bool) { return true, false }
	deps.ProcessReport = func(string, string) (string, bool) {
		if !published.Load() {
			return "", false
		}
		return "handle=command-1 termination=exited exit_code=0", true
	}
	loop.SetDeps(deps)
	delivered := recordDeliveries(loop)

	lease, err := store.Arm(t.Context(), awaitstore.Lease{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}}})
	testutil.FailErr(t, "arm process wait", err)
	if done := reconcileWaitConditions(t.Context(), loop.Subscriptions, store, lease); done {
		t.Fatal("reconciliation settled an ended job before its completion was published")
	}
	published.Store(true)
	if done := reconcileWaitConditions(t.Context(), loop.Subscriptions, store, lease); !done {
		t.Fatal("reconciliation did not settle the published completion")
	}
	testutil.WaitFor(t, "the completion report is delivered", func() bool { return len(delivered()) == 1 })
	loop.Turns.WaitForAsyncTurns(t.Context())
	if winner := delivered()[0]; winner.Report == "" || winner.Outcome != "satisfied" {
		t.Fatalf("reconciled winner = %+v", winner)
	}

	// A wait on a finished job returns inline with the same account.
	out, err := reg.Run(t.Context(), "wait", completionWaitArgs(), tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s1",
		ProjectID: testdbseed.DefaultProjectID}})
	testutil.FailErr(t, "wait on finished job", err)
	if !strings.Contains(out, "termination=exited") {
		t.Fatalf("inline completion lacks its report: %s", out)
	}
}

func TestTimedProcessWaitReturnsPublishedFailure(t *testing.T) {
	loop, store, reg := completionWaitFixture(t)
	deps := loopDepsSnapshotForTest(loop)
	deps.ProcessState = func(string, string) (bool, bool) { return true, false }
	const report = "handle=command-1 termination=exited exit_code=1 output=command#16"
	deps.ProcessReport = func(string, string) (string, bool) { return report, true }
	loop.SetDeps(deps)
	args := completionWaitArgs()
	delete(args, "until_complete")
	args["timeout_ms"] = 1000
	shown := &tools.ToolInvocationOut{}
	out, err := reg.Run(t.Context(), "wait", args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID}, Effects: tools.InvocationEffects{Out: shown},
	})
	testutil.FailErr(t, "wait after failed process exit", err)
	var result WaitToolResult
	testutil.FailErr(t, "decode wait outcome", json.Unmarshal([]byte(out), &result))
	if result.Status != "process_done" || len(result.Conditions) != 1 || result.Conditions[0].Report != report {
		t.Fatalf("terminal failure was lost: %+v", result)
	}
	var shownIDs []string
	for _, end := range shown.ShownEnds {
		shownIDs = append(shownIDs, end.SourceID)
	}
	if !slices.Equal(shownIDs, result.Conditions[0].Handles) {
		t.Fatalf("shown ends = %v, want %v", shownIDs, result.Conditions[0].Handles)
	}
	active, err := store.Active(t.Context())
	testutil.FailErr(t, "read leases", err)
	if len(active) != 0 {
		t.Fatalf("completed process parked: %+v", active)
	}
}

func TestTimedProcessWaitReportsUnavailableHandle(t *testing.T) {
	loop, _, reg := completionWaitFixture(t)
	deps := loopDepsSnapshotForTest(loop)
	deps.ProcessState = func(string, string) (bool, bool) { return false, false }
	loop.SetDeps(deps)
	args := completionWaitArgs()
	delete(args, "until_complete")
	shown := &tools.ToolInvocationOut{}
	out, err := reg.Run(t.Context(), "wait", args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID}, Effects: tools.InvocationEffects{Out: shown},
	})
	testutil.FailErr(t, "wait on unavailable process", err)
	var result WaitToolResult
	testutil.FailErr(t, "decode unavailable outcome", json.Unmarshal([]byte(out), &result))
	if len(result.Conditions) != 1 || result.Conditions[0].Outcome != "unavailable" || len(shown.ShownEnds) != 0 {
		t.Fatalf("unknown handle presented as completion: %+v, shown %v", result, shown.ShownEnds)
	}
}

func TestCommandEndSurvivesARefusedLeaseWrite(t *testing.T) {
	loop, store, _ := completionWaitFixture(t)
	deps := loopDepsSnapshotForTest(loop)
	deps.ProcessState = func(string, string) (bool, bool) { return true, false }
	deps.ProcessReport = func(string, string) (string, bool) { return "first report", true }
	loop.SetDeps(deps)
	delivered := recordDeliveries(loop)
	ctx := t.Context()
	lease, err := store.Arm(ctx, awaitstore.Lease{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID,
		Conditions: []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}}})
	testutil.FailErr(t, "arm process wait", err)
	_, err = store.DB.ExecContext(ctx, `CREATE TRIGGER refuse BEFORE UPDATE ON wait_leases BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(t, "refuse settlement", err)
	if !reconcileWaitConditions(ctx, loop.Subscriptions, store, lease) {
		t.Fatal("a completed command still requires polling after the failed write")
	}
	if len(delivered()) != 0 {
		t.Fatal("delivered the command before recording the end")
	}
	deps = loopDepsSnapshotForTest(loop)
	deps.ProcessState = func(string, string) (bool, bool) { return false, false }
	loop.SetDeps(deps)
	_, err = store.DB.ExecContext(ctx, "DROP TRIGGER refuse")
	testutil.FailErr(t, "permit settlement", err)
	loop.Subscriptions.recordEndings(ctx)
	loop.Turns.WaitForAsyncTurns(ctx)
	if got := delivered(); len(got) != 1 || got[0].Report != "first report" {
		t.Fatalf("recorded command end = %+v", got)
	}
}

// A wait that reaches its deadline carries what the sandbox refused the job it
// was for, and that job is not what ended it.
func TestADeadlineNamesWhatTheAwaitedJobWasRefused(t *testing.T) {
	loop, _, reg := completionWaitFixture(t)
	delivered := recordDeliveries(loop)
	deps := loopDepsSnapshotForTest(loop)
	const report = "handle=command-1 state=running"
	deps.RefusedWhileRunning = func(sessionID string, handles []string, anyProcess bool) string {
		if sessionID != "s1" || !slices.Equal(handles, []string{"command-1"}) || anyProcess {
			t.Errorf("asked for %s %v any=%t", sessionID, handles, anyProcess)
		}
		return report
	}
	loop.SetDeps(deps)
	args := completionWaitArgs()
	delete(args, "until_complete")
	args["timeout_ms"] = 1
	_, err := reg.Run(t.Context(), "wait", args, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s1",
		ProjectID: testdbseed.DefaultProjectID}})
	testutil.FailErr(t, "park process wait", err)
	testutil.WaitFor(t, "the deadline is delivered", func() bool { return len(delivered()) == 1 })
	loop.Turns.WaitForAsyncTurns(t.Context())
	if winner := delivered()[0]; winner.Outcome != awaitstore.OutcomeTimedOut || winner.Report != report {
		t.Fatalf("deadline winner = %+v", winner)
	}
}

// toldRefusal is a failure that the agent learns of by another way: before the
// wake is judged, or while its report is rendered.
type toldRefusal struct{ told bool }

func (r *toldRefusal) Observe()       { r.told = true }
func (r *toldRefusal) Observed() bool { return r.told }

// A wake for a failure that has been told since does not end a wait with an
// empty report. The job's end still ends it.
func TestAToldRefusalEndsNoWait(t *testing.T) {
	for name, toldBefore := range map[string]bool{"told before the wake": true, "told while the wake is judged": false} {
		t.Run(name, func(t *testing.T) {
			loop, _, reg := completionWaitFixture(t)
			delivered := recordDeliveries(loop)
			_, err := reg.Run(t.Context(), "wait", completionWaitArgs(), tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s1",
				ProjectID: testdbseed.DefaultProjectID}})
			testutil.FailErr(t, "park process wait", err)
			told := &toldRefusal{told: toldBefore}
			loop.Nudges.NudgeProcessRefused(t.Context(), "s1", "command-1", anchor.Envelope{Observation: told, CommandRefusal: func(context.Context) string {
				told.Observe()
				return ""
			}})
			loop.Turns.WaitForAsyncTurns(t.Context())
			if got := delivered(); len(got) != 0 || !loop.Waits.IsSleeping("s1") {
				t.Fatalf("a told failure ended the wait: %+v", got)
			}
			loop.Nudges.NudgeProcessFinished(t.Context(), "s1", "command-1", anchor.Envelope{CommandCompletionDigest: "handle=command-1 exit_code=0"})
			testutil.WaitFor(t, "the end is delivered", func() bool { return len(delivered()) == 1 })
			loop.Turns.WaitForAsyncTurns(t.Context())
		})
	}
}
