package loopwake

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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
	loop, store := completionWaitFixture(t)
	delivered := recordDeliveries(loop)
	takeUpCompletionWait(t, loop, store)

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
	loop, store := completionWaitFixture(t)
	delivered := recordDeliveries(loop)
	takeUpCompletionWait(t, loop, store)
	report := "handle=command-1 termination=timed_out exit_code=-1"
	loop.Nudges.NudgeProcessFinished(t.Context(), "s1", "command-1", anchor.Envelope{CommandCompletionDigest: report})
	testutil.WaitFor(t, "the completion report is delivered", func() bool { return len(delivered()) == 1 })
	loop.Turns.WaitForAsyncTurns(t.Context())
	if winner := delivered()[0]; winner.Outcome != "satisfied" || winner.Report != report {
		t.Fatalf("completion winner = %+v", winner)
	}
}

func TestReconciliationWaitsForThePublishedCompletion(t *testing.T) {
	loop, store := completionWaitFixture(t)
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

}

func TestCommandEndSurvivesARefusedLeaseWrite(t *testing.T) {
	loop, store := completionWaitFixture(t)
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
	loop, store := completionWaitFixture(t)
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
	takeUpLease(t, loop, store, awaitstore.Lease{
		SessionID: "s1", Deadline: time.Now().UTC().Add(time.Millisecond),
		Conditions: []awaitstore.Condition{waitOn(WaitTriggerProcessDone, "command-1")},
	})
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
			loop, store := completionWaitFixture(t)
			delivered := recordDeliveries(loop)
			takeUpCompletionWait(t, loop, store)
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
