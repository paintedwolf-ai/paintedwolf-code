package loopwake

import (
	"context"
	"encoding/json"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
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

	var unrelatedRendered atomic.Bool
	loop.Nudges.NudgeProcessRefused(t.Context(), "s1", "unrelated", anchor.Envelope{CommandRefusal: func(context.Context) string {
		unrelatedRendered.Store(true)
		return "other job"
	}})
	if !loop.Waits.IsSleeping("s1") {
		t.Fatal("another job's refusal ended the wait")
	}
	if unrelatedRendered.Load() {
		t.Fatal("unmatched wait invoked CommandRefusal before matching")
	}
	if ticket := loop.Nudges.NudgeProcessRefused(t.Context(), "", "command-1", anchor.Envelope{}); ticket != nil {
		t.Fatalf("empty session refusal returned ticket %+v", ticket)
	}
	if got := processWakeReport(t.Context(), anchor.ProcessRefused, anchor.Envelope{}); got != "" {
		t.Fatalf("nil CommandRefusal report = %q, want empty", got)
	}
	report := "handle=command-1 state=running\nsandbox_refusals:\n- network-bind /tmp/u.sock (limactl) count=1 recovery=host_execution"
	loop.Nudges.NudgeProcessRefused(t.Context(), "s1", "command-1", anchor.Envelope{CommandRefusal: func(context.Context) string { return report }})
	testutil.WaitFor(t, "the refusal report is delivered", func() bool { return len(delivered()) == 1 })
	loop.Turns.WaitForAsyncTurns(t.Context())
	winner := delivered()[0]
	if winner.Outcome != "refused" || winner.Report != report || winner.Handles[0] != "command-1" {
		t.Fatalf("refusal winner = %+v", winner)
	}
	if loop.Waits.IsSleeping("s1") {
		t.Fatal("refusal left the agent sleeping")
	}
}

func TestWorkerOwnedWaitBuildsRefusalReportOnlyOnMatch(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "s1", testdbseed.DefaultProjectID)
	_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, agent_type, prompt, brief, created_at)
		VALUES ('job-1', ?, 's1', 'implementer', 'fixture', 'fixture', ?)`,
		testdbseed.DefaultProjectID, time.Now().UTC().Format(time.RFC3339Nano))
	testutil.FailErr(t, "seed worker job", err)
	store := &awaitstore.Store{DB: database}
	loop := NewLoopEngine()
	loop.Subscriptions.SetWaitStore(store)
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusBusy}, nil
	}
	loop.SetDeps(deps)
	t.Cleanup(func() { loop.ForgetSession(context.Background(), "s1") })

	conditions := []awaitstore.Condition{{Kind: "process_done", Handles: []string{"command-1"}}}
	deadline := time.Now().Add(time.Hour)
	_, err = store.Arm(t.Context(), awaitstore.Lease{
		SessionID:   "s1",
		ProjectID:   testdbseed.DefaultProjectID,
		WorkerJobID: "job-1",
		Deadline:    deadline,
		Conditions:  conditions,
	})
	testutil.FailErr(t, "arm worker-owned wait", err)
	triggers, handles := triggersFromConditions(conditions)
	loop.Waits.EnterSleep(t.Context(), "s1", deadline, "fixture", triggers, handles, SleepMoverHost, SleepHoldExplicitWait)

	var unmatchedRendered atomic.Bool
	loop.Nudges.NudgeProcessRefused(t.Context(), "s1", "unrelated", anchor.Envelope{CommandRefusal: func(context.Context) string {
		unmatchedRendered.Store(true)
		return "other job"
	}})
	if unmatchedRendered.Load() {
		t.Fatal("unmatched worker-owned wait invoked CommandRefusal before matching")
	}

	var matchedRendered atomic.Bool
	loop.Nudges.NudgeProcessRefused(t.Context(), "s1", "command-1", anchor.Envelope{CommandRefusal: func(context.Context) string {
		matchedRendered.Store(true)
		return "handle=command-1 state=running"
	}})
	if !matchedRendered.Load() {
		t.Fatal("matched worker-owned wait did not build refusal report")
	}
	if _, active, err := store.ForSession(t.Context(), "s1"); err != nil || active {
		t.Fatalf("worker-owned wait still active after matched refusal: active=%v err=%v", active, err)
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
	var observed []string
	deps.ObserveProcess = func(sessionID, handle string) { observed = append(observed, sessionID, handle) }
	loop.SetDeps(deps)
	args := completionWaitArgs()
	delete(args, "until_complete")
	args["timeout_ms"] = 1000
	out, err := reg.Run(t.Context(), "wait", args, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID}})
	testutil.FailErr(t, "wait after failed process exit", err)
	var result WaitToolResult
	testutil.FailErr(t, "decode wait outcome", json.Unmarshal([]byte(out), &result))
	if result.Status != "process_done" || len(result.Conditions) != 1 || result.Conditions[0].Report != report {
		t.Fatalf("terminal failure was lost: %+v", result)
	}
	if len(observed) != 2 || observed[0] != "s1" || observed[1] != result.Conditions[0].Handles[0] {
		t.Fatalf("observed exits = %v", observed)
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
	deps.ObserveProcess = func(_, handle string) { t.Errorf("observed unavailable job %q", handle) }
	loop.SetDeps(deps)
	args := completionWaitArgs()
	delete(args, "until_complete")
	out, err := reg.Run(t.Context(), "wait", args, tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "s1", ProjectID: testdbseed.DefaultProjectID}})
	testutil.FailErr(t, "wait on unavailable process", err)
	var result WaitToolResult
	testutil.FailErr(t, "decode unavailable outcome", json.Unmarshal([]byte(out), &result))
	if len(result.Conditions) != 1 || result.Conditions[0].Outcome != "unavailable" {
		t.Fatalf("unknown handle presented as completion: %+v", result)
	}
}
