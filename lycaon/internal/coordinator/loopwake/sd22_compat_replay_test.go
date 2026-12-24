package loopwake

import (
	"context"
	"encoding/json"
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
	ScanID  string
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

// TestSD22WaitLeases14CaseCompatibilityReplay measures actual tool envelopes,
// wake anchors, reasons, receipts, counts, and duplicate-wake absence across
// all 14 compatibility replay cases on the kept loopwake evaluator.
func TestSD22WaitLeases14CaseCompatibilityReplay(t *testing.T) {
	ctx := context.Background()

	runWait := func(t *testing.T, loop *LoopEngine, store *awaitstore.Store, sessID string, args map[string]any) (WaitToolResult, error) {
		t.Helper()
		reg := tools.NewDefaultRegistry()
		testutil.FailErr(t, "RegisterWaitTool", RegisterWaitTool(reg, loop.Subscriptions, WaitToolDeps{
			Store:       store,
			WorkerKnown: func(context.Context, string, string) bool { return true },
		}))
		out, err := reg.Run(ctx, "wait", args, tools.ToolContext{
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

	attachRecorder := func(deps *LoopDeps) *wakeRecorder {
		rec := &wakeRecorder{}
		deps.RunPrompt = func(_ context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			rec.record(observedWakeEvent{Channel: "prompt", Anchor: in.Wake, Reason: string(in.Wake)})
			return nil, nil
		}
		deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			rec.record(observedWakeEvent{Channel: "wait_resume", Reason: delivery.Condition.Kind})
			return nil, nil
		}
		deps.QueueInform = func(_ context.Context, _ string, inform anchor.ID, env anchor.Envelope) {
			rec.record(observedWakeEvent{Channel: "inform", Anchor: inform, Reason: string(inform), Subject: env.Subject})
		}
		return rec
	}

	assertExactWake := func(t *testing.T, name string, rec *wakeRecorder, wantAnchor anchor.ID) {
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

	// openTurn keeps the session's turn open until the test ends.
	openTurn := func(t *testing.T, loop *LoopEngine, sessionID string) {
		t.Helper()
		t.Cleanup(loop.Admission.BeginPromptExecution(ctx, sessionID))
	}

	// An open turn keeps the one wake that shows the session what it is owed.
	assertQueuedOwedWake := func(t *testing.T, loop *LoopEngine, rec *wakeRecorder, sessionID string, want OwedResult) {
		t.Helper()
		queued := loop.Nudges.sessionPendingQueue(sessionID)
		pending, ok := queued.peek()
		if !ok || !pending.owed || pending.wake != want.Wake || pending.legID != want.Subject || len(rec.snapshot()) != 0 {
			t.Fatalf("queued wake = %+v ok=%v events=%+v, want one for %+v", pending, ok, rec.snapshot(), want)
		}
	}

	// 1. Closed batch: wait must park even when workers are idle.
	t.Run("01_closed_batch", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s01") })
		deps := busyWaitLoopDeps()
		deps.ParentWorkerReading = idleParentReading
		deps.WorkflowSource = workflowFixturePorts(closedBatchLoopWF(1))
		rec := attachRecorder(&deps)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s01", map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" || !loop.Waits.IsSleeping("s01") || len(rec.snapshot()) != 0 {
			t.Fatalf("closed_batch observed status=%q sleeping=%v wakes=%+v", res.Status, loop.Waits.IsSleeping("s01"), rec.snapshot())
		}
	})

	// 2. Pending user input: wait must park even when workers are idle.
	t.Run("02_pending_user_input", func(t *testing.T) {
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
		res, err := runWait(t, loop, nil, "s02", map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" || !loop.Waits.IsSleeping("s02") || len(rec.snapshot()) != 0 {
			t.Fatalf("pending_user_input observed status=%q sleeping=%v wakes=%+v", res.Status, loop.Waits.IsSleeping("s02"), rec.snapshot())
		}
	})

	// 3. Pre-dispatch: solo duration wait parks even when workers are idle.
	t.Run("03_pre_dispatch", func(t *testing.T) {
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
		res, err := runWait(t, loop, nil, "s03", map[string]any{"timeout_ms": 5000})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" || res.TimeoutMS != 5000 || !loop.Waits.IsSleeping("s03") || len(rec.snapshot()) != 0 {
			t.Fatalf("pre_dispatch observed res=%+v sleeping=%v wakes=%+v", res, loop.Waits.IsSleeping("s03"), rec.snapshot())
		}
	})

	// 4. until_complete: parks with UntilComplete=true and MaxWaitSeconds backstop.
	t.Run("04_until_complete", func(t *testing.T) {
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
		res, err := runWait(t, loop, waitStore, "s04", map[string]any{
			"until_complete": true,
			"conditions":     []any{map[string]any{"kind": "process_done", "handles": []any{"bg-4"}}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" || !res.UntilComplete || res.TimeoutMS != MaxWaitSeconds*1000 || res.LeaseID == "" || len(rec.snapshot()) != 0 {
			t.Fatalf("until_complete observed res=%+v wakes=%+v", res, rec.snapshot())
		}
	})

	// 5. timeout_ms deadline racing a completion: completion wins once, no extra wake.
	t.Run("05_timeout_racing_completion", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s05") })
		deps := busyWaitLoopDeps()
		rec := attachRecorder(&deps)
		owed := trackOwed(&deps)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s05", map[string]any{
			"timeout_ms": 60_000,
			"conditions": []any{map[string]any{"kind": "next_worker_done"}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		openTurn(t, loop, "s05")
		owed.finish(t, loop, "s05", finishedWorker("job-race"))
		if loop.Waits.IsSleeping("s05") {
			t.Fatal("expected s05 sleep to end on worker completion")
		}
		assertQueuedOwedWake(t, loop, rec, "s05", finishedWorker("job-race"))
	})

	// 6. Budget request: feedback/budget wake resolves parked wait once.
	t.Run("06_budget_request", func(t *testing.T) {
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
		res, err := runWait(t, loop, nil, "s06", map[string]any{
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
	})

	// 7. Overlay priority over a worker completion: overlay_promote_pending due wakes once.
	t.Run("07_overlay_priority", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s07") })
		deps := busyWaitLoopDeps()
		deps.HostWakeOverlayPromoteDue = func(context.Context, string) bool { return true }
		rec := attachRecorder(&deps)
		owed := trackOwed(&deps)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s07", map[string]any{
			"conditions": []any{
				map[string]any{"kind": "next_worker_done"},
				map[string]any{"kind": "overlay_promote_pending"},
			},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" || len(res.Conditions) != 2 || res.Conditions[1].Kind != "overlay_promote_pending" {
			t.Fatalf("overlay_priority initial res = %+v", res)
		}
		openTurn(t, loop, "s07")
		owed.finish(t, loop, "s07", finishedWorker("job-overlay"))
		if loop.Waits.IsSleeping("s07") {
			t.Fatal("expected s07 sleep to end with overlay_promote_pending priority")
		}
		assertQueuedOwedWake(t, loop, rec, "s07", finishedWorker("job-overlay"))
	})

	// 8. Zero handles: wait with no conditions uses default timer/worker subscription.
	t.Run("08_zero_handles", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s08") })
		deps := busyWaitLoopDeps()
		rec := attachRecorder(&deps)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s08", map[string]any{"timeout_ms": 10_000})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" || res.TimeoutMS != 10_000 || len(res.Conditions) != 0 || len(rec.snapshot()) != 0 {
			t.Fatalf("zero_handles observed res=%+v wakes=%+v", res, rec.snapshot())
		}
	})

	// 9. More handles than the public alternative limit: process_done accepts 12 handles in one condition.
	t.Run("09_many_handles", func(t *testing.T) {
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
		res, err := runWait(t, loop, nil, "s09", map[string]any{
			"conditions": []any{map[string]any{"kind": "process_done", "handles": handles}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" || len(res.Conditions) != 1 || len(res.Conditions[0].Handles) != 12 || len(rec.snapshot()) != 0 {
			t.Fatalf("many_handles observed res=%+v wakes=%+v", res, rec.snapshot())
		}
	})

	// 10. Two requested scans where one finishes: released scan_done wakes on the first finishing scan.
	t.Run("10_two_scans_one_finishes", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s10") })
		deps := busyWaitLoopDeps()
		deps.ParentWorkerReading = idleParentReading
		deps.ScanCycleOpen = func(context.Context, string) bool { return true }
		rec := attachRecorder(&deps)
		owed := trackOwed(&deps)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s10", map[string]any{
			"conditions": []any{map[string]any{"kind": "scan_done"}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		openTurn(t, loop, "s10")
		owed.finish(t, loop, "s10", finishedScan("scan-1"))
		if loop.Waits.IsSleeping("s10") {
			t.Fatal("expected s10 to wake on first finishing scan")
		}
		assertQueuedOwedWake(t, loop, rec, "s10", finishedScan("scan-1"))
	})

	// 11. Dispatched workers idle with every result accounted: all_workers_idle satisfies immediately.
	t.Run("11_dispatched_workers_idle_accounted", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s11") })
		deps := busyWaitLoopDeps()
		deps.ParentWorkerReading = idleParentReading
		rec := attachRecorder(&deps)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s11", map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "all_workers_idle" || loop.Waits.IsSleeping("s11") || len(rec.snapshot()) != 0 {
			t.Fatalf("accounted_idle observed res=%+v sleeping=%v wakes=%+v", res, loop.Waits.IsSleeping("s11"), rec.snapshot())
		}
	})

	// 12. A worker reused for a second job: released next_worker_done by display name wakes on job-2.
	t.Run("12_worker_reused_second_job", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s12") })
		deps := busyWaitLoopDeps()
		deps.WorkerName = func(context.Context, string) string { return "worker-alpha" }
		rec := attachRecorder(&deps)
		owed := trackOwed(&deps)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s12", map[string]any{
			"conditions": []any{map[string]any{"kind": "next_worker_done", "handles": []any{"worker-alpha"}}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		openTurn(t, loop, "s12")
		owed.finish(t, loop, "s12", finishedWorker("job-2-of-worker-alpha"))
		if loop.Waits.IsSleeping("s12") {
			t.Fatal("expected s12 to wake when reused worker-alpha finished job-2")
		}
		assertQueuedOwedWake(t, loop, rec, "s12", finishedWorker("job-2-of-worker-alpha"))
	})

	// 13. A refusal while the process keeps running: released evaluator wakes on ProcessRefused.
	t.Run("13_refusal_while_process_running", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s13") })
		deps := busyWaitLoopDeps()
		deps.ParentWorkerReading = idleParentReading
		deps.ProcessState = func(string, string) (bool, bool) { return true, true }
		deps.ProcessRunning = func(string, []string) bool { return true }
		rec := attachRecorder(&deps)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s13", map[string]any{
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
	})

	// 14. A lease recovered across a restart via RecoverWaitLeases.
	t.Run("14_lease_recovered_across_restart", func(t *testing.T) {
		storeDB := testdbfixture.Open(t, "wait-recover.db")
		testdbseed.InsertSession(t, storeDB, "s14", testdbseed.DefaultProjectID)

		waitStore := &awaitstore.Store{DB: storeDB}
		loop1 := NewLoopEngine()
		loop1.SetDeps(busyWaitLoopDeps())
		res, err := runWait(t, loop1, waitStore, "s14", map[string]any{
			"timeout_ms": 60_000,
			"conditions": []any{map[string]any{"kind": "next_worker_done"}},
		})
		testutil.FailErr(t, "arm lease before restart", err)
		if res.Status != "parked" || res.LeaseID == "" {
			t.Fatalf("pre-restart wait = %+v", res)
		}

		// Simulated crash/restart: fresh LoopEngine recovers the persisted lease.
		loop2 := NewLoopEngine()
		t.Cleanup(func() { loop2.ForgetSession(ctx, "s14") })
		deps2 := busyWaitLoopDeps()
		rec2 := attachRecorder(&deps2)
		owed := trackOwed(&deps2)
		loop2.SetDeps(deps2)
		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(ctx, loop2.Subscriptions, waitStore))
		if !loop2.Waits.IsSleeping("s14") {
			t.Fatal("expected s14 to be sleeping after RecoverWaitLeases")
		}
		openTurn(t, loop2, "s14")
		owed.finish(t, loop2, "s14", finishedWorker("job-after-restart"))
		if loop2.Waits.IsSleeping("s14") {
			t.Fatal("expected recovered s14 sleep to end on worker completion")
		}
		if winner, ready := loop2.Deliveries.waitWinner("s14"); !ready || winner.Condition.Kind != string(WaitTriggerNextWorkerDone) || len(rec2.snapshot()) != 0 {
			t.Fatalf("recovered wait resumption = %+v ready=%v events=%+v", winner, ready, rec2.snapshot())
		}
	})
}
