package loopwake

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type observedWakeEvent struct {
	Channel string
	Anchor  anchor.ID
	Reason  string
	Subject string
}

type wakeRecorder struct {
	mu     sync.Mutex
	events []observedWakeEvent
}

func (r *wakeRecorder) record(ev observedWakeEvent) {
	r.mu.Lock()
	r.events = append(r.events, ev)
	r.mu.Unlock()
}

func (r *wakeRecorder) snapshot() []observedWakeEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]observedWakeEvent, len(r.events))
	copy(out, r.events)
	return out
}

// runReleasedWait calls the wait tool as a coordinator does.
func runReleasedWait(t *testing.T, loop *LoopEngine, store *awaitstore.Store, sessID string, args map[string]any) (WaitToolResult, error) {
	t.Helper()
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "RegisterWaitTool", RegisterWaitTool(reg, loop.Subscriptions, WaitToolDeps{
		Store:       store,
		WorkerKnown: func(context.Context, string, string) (bool, error) { return true, nil },
	}))
	out, err := reg.Run(t.Context(), "wait", args, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  sessID,
			ProjectID:  testdbseed.DefaultProjectID,
			ToolCallID: "tc-" + sessID,
			Agent:      orchestration.ProfileCoordinator,
		},
		Effects: tools.InvocationEffects{Out: &tools.ToolInvocationOut{}},
	})
	if err != nil {
		return WaitToolResult{}, err
	}
	var res WaitToolResult
	testutil.FailErr(t, "decode wait result", json.Unmarshal([]byte(out), &res))
	return res, nil
}

// attachRecorder records every wake that deps would deliver.
func attachRecorder(deps *LoopDeps) *wakeRecorder {
	rec := &wakeRecorder{}
	deps.RunPrompt = func(_ context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
		rec.record(observedWakeEvent{Channel: "prompt", Anchor: in.Wake, Reason: string(in.Wake)})
		return nil, nil
	}
	deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		rec.record(observedWakeEvent{Channel: "wait_resume", Reason: delivery.Condition.Kind})
		return nil, delivery.Admitted()
	}
	deps.QueueInform = func(_ context.Context, _ string, inform anchor.ID, env anchor.Envelope) {
		rec.record(observedWakeEvent{Channel: "inform", Anchor: inform, Reason: string(inform), Subject: env.Subject})
	}
	return rec
}

// assertExactWake fails unless rec saw one wake, and that one is wantAnchor. A
// resumed wait counts under the kind of condition that ended it.
func assertExactWake(t *testing.T, name string, rec *wakeRecorder, wantAnchor anchor.ID) {
	t.Helper()
	evs := rec.snapshot()
	var matching int
	for _, ev := range evs {
		if ev.Anchor == wantAnchor || ev.Reason == string(wantAnchor) {
			matching++
		}
	}
	if len(evs) == 0 {
		t.Fatalf("%s: observed 0 wake events, want 1 (%s)", name, wantAnchor)
	}
	if matching != 1 {
		t.Fatalf("%s: observed %d matching wakes for %s (all=%+v), want exactly 1", name, matching, wantAnchor, evs)
	}
	if len(evs) > 1 {
		t.Fatalf("%s: observed %d duplicate/extra wakes (all=%+v), want 1", name, len(evs)-1, evs)
	}
}

// Closed batch: wait must park even when workers are idle.
func TestReleasedWaitClosedBatch(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s01") })
	deps := busyWaitLoopDeps()
	deps.ParentWorkerReading = idleParentReading
	deps.WorkflowSource = workflowFixturePorts(closedBatchLoopWF(1))
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s01", map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" || !loop.Waits.IsSleeping("s01") || len(rec.snapshot()) != 0 {
		t.Fatalf("closed_batch observed status=%q sleeping=%v wakes=%+v", res.Status, loop.Waits.IsSleeping("s01"), rec.snapshot())
	}
}

// Pending user input: wait must park even when workers are idle.
func TestReleasedWaitPendingUserInput(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s02") })
	deps := busyWaitLoopDeps()
	deps.ParentWorkerReading = idleParentReading
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run:  &api.WorkflowRun{ID: "run-02", Status: api.WorkflowRunStatusRunning},
		vars: map[string]any{"user_feedback": map[string]any{"phase-1": map[string]any{"pending": true}}},
	})
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s02", map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" || !loop.Waits.IsSleeping("s02") || len(rec.snapshot()) != 0 {
		t.Fatalf("pending_user_input observed status=%q sleeping=%v wakes=%+v", res.Status, loop.Waits.IsSleeping("s02"), rec.snapshot())
	}
}

// Pre-dispatch: solo duration wait parks even when workers are idle.
func TestReleasedWaitPreDispatch(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s03") })
	deps := busyWaitLoopDeps()
	deps.ParentWorkerReading = idleParentReading
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-03", Status: api.WorkflowRunStatusRunning},
		vars: map[string]any{
			"coordinator_batch": map[string]any{"phase": batch.PhasePreDispatch, "seq": 1},
		},
	})
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s03", map[string]any{"timeout_ms": 5000})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" || res.TimeoutMS != 5000 || !loop.Waits.IsSleeping("s03") || len(rec.snapshot()) != 0 {
		t.Fatalf("pre_dispatch observed res=%+v sleeping=%v wakes=%+v", res, loop.Waits.IsSleeping("s03"), rec.snapshot())
	}
}

// until_complete: parks with UntilComplete=true and MaxWaitSeconds backstop.
func TestReleasedWaitUntilComplete(t *testing.T) {
	ctx := context.Background()
	storeDB := testdbfixture.Open(t, "until-complete.db")
	testdbseed.InsertSession(t, storeDB, "s04", testdbseed.DefaultProjectID)
	waitStore := &awaitstore.Store{DB: storeDB}
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s04") })
	deps := busyWaitLoopDeps()
	deps.ProcessState = func(string, string) (bool, bool) { return true, true }
	deps.ProcessRunning = func(string, []string) bool { return true }
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, waitStore, "s04", map[string]any{
		"until_complete": true,
		"conditions":     []any{map[string]any{"kind": "process_done", "handles": []any{"bg-4"}}},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" || !res.UntilComplete || res.TimeoutMS != MaxWaitSeconds*1000 || res.LeaseID == "" || len(rec.snapshot()) != 0 {
		t.Fatalf("until_complete observed res=%+v wakes=%+v", res, rec.snapshot())
	}
}

// timeout_ms deadline racing a completion: completion wins once, no extra wake.
func TestReleasedWaitTimeoutRacingCompletion(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s05") })
	deps := waitingLoopDeps()
	rec := attachRecorder(&deps)
	owed := trackOwed(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s05", map[string]any{
		"timeout_ms": 60_000,
		"conditions": []any{map[string]any{"kind": "next_worker_done"}},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" {
		t.Fatalf("status = %q, want parked", res.Status)
	}
	owed.finish(t, loop, "s05", finishedWorker("job-race"))
	if loop.Waits.IsSleeping("s05") {
		t.Fatal("expected s05 sleep to end on worker completion")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "timeout_racing_completion", rec, anchor.WorkerTaskFinished)
	owed.assertShown(t, "job-race")
}

// Budget request: feedback/budget wake resolves parked wait once.
func TestReleasedWaitBudgetRequest(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s06") })
	deps := busyWaitLoopDeps()
	workerIdle := false
	deps.ParentWorkerReading = func(ctx context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
		if workerIdle {
			return idleParentReading(ctx, sess)
		}
		return busyParentReading(ctx, sess)
	}
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s06", map[string]any{
		"conditions": []any{map[string]any{"kind": "next_worker_done"}},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" {
		t.Fatalf("status = %q, want parked", res.Status)
	}
	workerIdle = true
	loop.Nudges.Nudge(ctx, "s06", anchor.FeedbackPending, anchor.FeedbackPending, "job-budget", anchor.Envelope{})
	if loop.Waits.IsSleeping("s06") {
		t.Fatal("expected s06 sleep to end on budget request")
	}
	assertExactWake(t, "budget_request", rec, anchor.FeedbackPending)
}

// Overlay priority over a worker completion: overlay_promote_pending due wakes once.
func TestReleasedWaitOverlayPriority(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s07") })
	deps := waitingLoopDeps()
	deps.HostWakeOverlayPromoteDue = func(context.Context, string) (bool, error) { return true, nil }
	rec := attachRecorder(&deps)
	owed := trackOwed(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s07", map[string]any{
		"conditions": []any{
			map[string]any{"kind": "next_worker_done"},
			map[string]any{"kind": "overlay_promote_pending"},
		},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" || len(res.Conditions) != 2 || res.Conditions[1].Kind != "overlay_promote_pending" {
		t.Fatalf("overlay_priority initial res = %+v", res)
	}
	owed.finish(t, loop, "s07", finishedWorker("job-overlay"))
	if loop.Waits.IsSleeping("s07") {
		t.Fatal("expected s07 sleep to end with overlay_promote_pending priority")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "overlay_priority", rec, anchor.WorkerTaskFinished)
	owed.assertShown(t, "job-overlay")
}

// Zero handles: wait with no conditions uses default timer/worker subscription.
func TestReleasedWaitZeroHandles(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s08") })
	deps := busyWaitLoopDeps()
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s08", map[string]any{"timeout_ms": 10_000})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" || res.TimeoutMS != 10_000 || len(res.Conditions) != 0 || len(rec.snapshot()) != 0 {
		t.Fatalf("zero_handles observed res=%+v wakes=%+v", res, rec.snapshot())
	}
}

// More handles than the public alternative limit: process_done accepts 12 handles in one condition.
func TestReleasedWaitManyHandles(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s09") })
	handles := make([]any, 0, 12)
	for i := 0; i < 12; i++ {
		handles = append(handles, "bg-"+string(rune('a'+i)))
	}
	deps := busyWaitLoopDeps()
	deps.ProcessState = func(string, string) (bool, bool) { return true, true }
	deps.ProcessRunning = func(string, []string) bool { return true }
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s09", map[string]any{
		"conditions": []any{map[string]any{"kind": "process_done", "handles": handles}},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" || len(res.Conditions) != 1 || len(res.Conditions[0].Handles) != 12 || len(rec.snapshot()) != 0 {
		t.Fatalf("many_handles observed res=%+v wakes=%+v", res, rec.snapshot())
	}
}

// Two requested scans where one finishes: released scan_done wakes on the first finishing scan.
func TestReleasedWaitTwoScansOneFinishes(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s10") })
	deps := waitingLoopDeps()
	deps.ParentWorkerReading = idleParentReading
	deps.ScanCycleOpen = func(context.Context, string) bool { return true }
	rec := attachRecorder(&deps)
	owed := trackOwed(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s10", map[string]any{
		"conditions": []any{map[string]any{"kind": "scan_done"}},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" {
		t.Fatalf("status = %q, want parked", res.Status)
	}
	owed.finish(t, loop, "s10", finishedScan("scan-1"))
	if loop.Waits.IsSleeping("s10") {
		t.Fatal("expected s10 to wake on first finishing scan")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "two_scans_one_finishes", rec, anchor.ScanFinished)
	owed.assertShown(t, "scan-1")
}

// Dispatched workers idle with every result accounted: all_workers_idle satisfies immediately.
func TestReleasedWaitDispatchedWorkersIdleAccounted(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s11") })
	deps := busyWaitLoopDeps()
	deps.ParentWorkerReading = idleParentReading
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s11", map[string]any{
		"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "all_workers_idle" || loop.Waits.IsSleeping("s11") || len(rec.snapshot()) != 0 {
		t.Fatalf("accounted_idle observed res=%+v sleeping=%v wakes=%+v", res, loop.Waits.IsSleeping("s11"), rec.snapshot())
	}
}

// A worker reused for a second job: released next_worker_done by display name wakes on job-2.
func TestReleasedWaitWorkerReusedSecondJob(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s12") })
	deps := waitingLoopDeps()
	deps.WorkerName = func(context.Context, string) (string, error) { return "worker-alpha", nil }
	round := workeroutcomes.WorkerReading{
		Key:   workeroutcomes.WorkerRoundKey{WorkerID: "worker-1", WorkerName: "worker-alpha", Ordinal: 2, JobID: "job-2-of-worker-alpha"},
		State: api.WorkerStateWorking, JobStatus: api.WorkerStatusRunning,
	}
	deps.ParentWorkerReading = func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
		return workeroutcomes.ParentReading{Known: true, Workers: []workeroutcomes.WorkerReading{round}}, nil
	}
	rec := attachRecorder(&deps)
	owed := trackOwed(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s12", map[string]any{
		"conditions": []any{map[string]any{"kind": "next_worker_done", "handles": []any{"worker-alpha"}}},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" {
		t.Fatalf("status = %q, want parked", res.Status)
	}
	round.State, round.JobStatus = api.WorkerStateDelivered, api.WorkerStatusComplete
	owed.finish(t, loop, "s12", finishedWorker("job-2-of-worker-alpha"))
	if loop.Waits.IsSleeping("s12") {
		t.Fatal("expected s12 to wake when reused worker-alpha finished job-2")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "worker_reused_second_job", rec, anchor.WorkerTaskFinished)
	owed.assertShown(t, "job-2-of-worker-alpha")
}

// A refusal while the process keeps running: released evaluator wakes on ProcessRefused.
func TestReleasedWaitRefusalWhileProcessRunning(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s13") })
	deps := busyWaitLoopDeps()
	deps.ParentWorkerReading = idleParentReading
	deps.ProcessState = func(string, string) (bool, bool) { return true, true }
	deps.ProcessRunning = func(string, []string) bool { return true }
	rec := attachRecorder(&deps)
	loop.SetDeps(deps)
	res, err := runReleasedWait(t, loop, nil, "s13", map[string]any{
		"conditions": []any{map[string]any{"kind": "process_done", "handles": []any{"proc-run-1"}}},
	})
	testutil.FailErr(t, "wait", err)
	if res.Status != "parked" {
		t.Fatalf("status = %q, want parked", res.Status)
	}
	loop.Nudges.NudgeProcessRefused(ctx, "s13", "proc-run-1", anchor.Envelope{Subject: "proc-run-1"})
	if loop.Waits.IsSleeping("s13") {
		t.Fatal("expected s13 to wake on ProcessRefused while process keeps running")
	}
	assertExactWake(t, "refusal_while_process_running", rec, anchor.ProcessRefused)
	if rec.snapshot()[0].Subject != "proc-run-1" {
		t.Fatalf("woke subject = %q, want proc-run-1", rec.snapshot()[0].Subject)
	}
}

// A stored wait for the next worker resumes the chat with the wait's own end and
// the worker's result, once, whether or not the host restarted in between.
func TestStoredWorkerWaitResumesAlikeAcrossRestart(t *testing.T) {
	for name, restart := range map[string]bool{"same host": false, "restarted host": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			storeDB := testdbfixture.Open(t, "wait-recover.db")
			testdbseed.InsertSession(t, storeDB, "s14", testdbseed.DefaultProjectID)
			waitStore := &awaitstore.Store{DB: storeDB}
			start := func() (*LoopEngine, *wakeRecorder, *owedLedger) {
				loop := NewLoopEngine()
				t.Cleanup(func() { loop.ForgetSession(ctx, "s14") })
				deps := waitingLoopDeps()
				rec := attachRecorder(&deps)
				owed := trackOwed(&deps)
				loop.SetDeps(deps)
				loop.Subscriptions.SetWaitStore(waitStore)
				return loop, rec, owed
			}
			loop, rec, owed := start()
			res, err := runReleasedWait(t, loop, waitStore, "s14", map[string]any{
				"timeout_ms": 60_000,
				"conditions": []any{map[string]any{"kind": "next_worker_done"}},
			})
			testutil.FailErr(t, "wait", err)
			if res.Status != "parked" || res.LeaseID == "" {
				t.Fatalf("wait = %+v", res)
			}
			if restart {
				loop, rec, owed = start()
				testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(ctx, loop.Subscriptions, waitStore))
			}
			if !loop.Waits.IsSleeping("s14") {
				t.Fatal("the chat does not wait")
			}
			owed.finish(t, loop, "s14", finishedWorker("job-1"))
			if loop.Waits.IsSleeping("s14") {
				t.Fatal("the finished worker did not end the wait")
			}
			loop.Turns.WaitForAsyncTurns(ctx)
			want := []observedWakeEvent{{Channel: "wait_resume", Reason: string(WaitTriggerNextWorkerDone)}}
			if got := rec.snapshot(); !slices.Equal(got, want) {
				t.Fatalf("wakes = %+v, want %+v", got, want)
			}
			owed.assertShown(t, "job-1")
		})
	}
}
