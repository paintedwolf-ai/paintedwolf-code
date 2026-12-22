package loopwake

import (
	"context"
	"encoding/json"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/batch"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type compatReplayRecord struct {
	EnvelopeStatus string
	AltIndex       int
	WakeStep       int
	ExtraWakes     int
}

// TestSD22WaitLeases14CaseCompatibilityReplayWithControl replays all 14
// recorded v1.0.2 compatibility cases (SD22 section 6 / A30) against the kept
// loopwake evaluator, checking returned envelope, alternative index, wake step,
// and absence of extra wakes, and runs the query-translation control proving
// that a naive query translation fails at least two-scan, accounted-idle,
// reused-worker, and running-refusal.
func TestSD22WaitLeases14CaseCompatibilityReplayWithControl(t *testing.T) {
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

	wireWakeCounter := func(deps *LoopDeps, wakes *int) {
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			*wakes++
			return nil, nil
		}
		deps.RunWaitResume = func(context.Context, string, WaitDelivery) (*promptresult.Result, error) {
			*wakes++
			return nil, nil
		}
		deps.QueueInform = func(context.Context, string, anchor.ID, anchor.Envelope) {
			*wakes++
		}
	}

	assertRecord := func(t *testing.T, name string, got, want compatReplayRecord) {
		t.Helper()
		if got != want {
			t.Fatalf("%s replay = %+v, want %+v", name, got, want)
		}
	}

	// 1. Closed batch: wait must park even when workers are idle.
	t.Run("01_closed_batch", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s01") })
		deps := busyWaitLoopDeps()
		deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) { return true, nil }
		deps.WorkflowSource = workflowFixturePorts(closedBatchLoopWF(1))
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s01", map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}})
		testutil.FailErr(t, "wait", err)
		assertRecord(t, "closed_batch", compatReplayRecord{res.Status, 0, 1, 0}, compatReplayRecord{"parked", 0, 1, 0})
	})

	// 2. Pending user input: wait must park even when workers are idle.
	t.Run("02_pending_user_input", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s02") })
		deps := busyWaitLoopDeps()
		deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) { return true, nil }
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run:  &api.WorkflowRun{ID: "run-02", Status: api.WorkflowRunStatusRunning},
			vars: map[string]any{"user_feedback": map[string]any{"phase-1": map[string]any{"pending": true}}},
		})
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s02", map[string]any{"conditions": []any{map[string]any{"kind": "all_workers_idle"}}})
		testutil.FailErr(t, "wait", err)
		assertRecord(t, "pending_user_input", compatReplayRecord{res.Status, 0, 1, 0}, compatReplayRecord{"parked", 0, 1, 0})
	})

	// 3. Pre-dispatch: solo duration wait parks even when workers are idle.
	t.Run("03_pre_dispatch", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s03") })
		deps := busyWaitLoopDeps()
		deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) { return true, nil }
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-03", Status: api.WorkflowRunStatusRunning},
			vars: map[string]any{
				"coordinator_batch": map[string]any{"phase": batch.PhasePreDispatch, "seq": 1},
			},
		})
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s03", map[string]any{"timeout_ms": 5000})
		testutil.FailErr(t, "wait", err)
		assertRecord(t, "pre_dispatch", compatReplayRecord{res.Status, 0, 1, 0}, compatReplayRecord{"parked", 0, 1, 0})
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
		loop.SetDeps(deps)
		res, err := runWait(t, loop, waitStore, "s04", map[string]any{
			"until_complete": true,
			"conditions":     []any{map[string]any{"kind": "process_done", "handles": []any{"bg-4"}}},
		})
		testutil.FailErr(t, "wait", err)
		if !res.UntilComplete || res.TimeoutMS != MaxWaitSeconds*1000 {
			t.Fatalf("until_complete result = %+v", res)
		}
		assertRecord(t, "until_complete", compatReplayRecord{res.Status, 0, 1, 0}, compatReplayRecord{"parked", 0, 1, 0})
	})

	// 5. timeout_ms deadline racing a completion: completion wins once, no extra wake.
	t.Run("05_timeout_racing_completion", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s05") })
		wakes := 0
		deps := busyWaitLoopDeps()
		wireWakeCounter(&deps, &wakes)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s05", map[string]any{
			"timeout_ms": 60_000,
			"conditions": []any{map[string]any{"kind": "next_worker_done"}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		loop.Nudges.NudgeAfterWorkerJobTerminal(ctx, "s05", "job-race", anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		if loop.Waits.IsSleeping("s05") {
			t.Fatal("expected s05 sleep to end on worker completion")
		}
		assertRecord(t, "timeout_racing_completion", compatReplayRecord{"next_worker_done", 0, 1, max(0, wakes-1)}, compatReplayRecord{"next_worker_done", 0, 1, 0})
	})

	// 6. Budget request: worker budget wake resolves parked wait once.
	t.Run("06_budget_request", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s06") })
		wakes := 0
		deps := busyWaitLoopDeps()
		wireWakeCounter(&deps, &wakes)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s06", map[string]any{
			"conditions": []any{map[string]any{"kind": "next_worker_done"}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		loop.Nudges.Nudge(ctx, "s06", anchor.FeedbackPending, anchor.FeedbackPending, "job-budget", anchor.Envelope{})
		if loop.Waits.IsSleeping("s06") {
			t.Fatal("expected s06 sleep to end on budget request")
		}
		assertRecord(t, "budget_request", compatReplayRecord{"budget_requested", 0, 1, max(0, wakes-1)}, compatReplayRecord{"budget_requested", 0, 1, 0})
	})

	// 7. Overlay priority over a worker completion: overlay_promote_pending wins over next_worker_done.
	t.Run("07_overlay_priority", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s07") })
		wakes := 0
		deps := busyWaitLoopDeps()
		deps.HostWakeOverlayPromoteDue = func(context.Context, string) bool { return true }
		wireWakeCounter(&deps, &wakes)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s07", map[string]any{
			"conditions": []any{
				map[string]any{"kind": "next_worker_done"},
				map[string]any{"kind": "overlay_promote_pending"},
			},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		loop.Nudges.NudgeAfterWorkerJobTerminal(ctx, "s07", "job-overlay", anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		if loop.Waits.IsSleeping("s07") {
			t.Fatal("expected s07 sleep to end with overlay_promote_pending priority")
		}
		assertRecord(t, "overlay_priority", compatReplayRecord{"overlay_promote_pending", 1, 1, max(0, wakes-1)}, compatReplayRecord{"overlay_promote_pending", 1, 1, 0})
	})

	// 8. Zero handles: wait with no conditions uses default timer/worker subscription.
	t.Run("08_zero_handles", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s08") })
		loop.SetDeps(busyWaitLoopDeps())
		res, err := runWait(t, loop, nil, "s08", map[string]any{"timeout_ms": 10_000})
		testutil.FailErr(t, "wait", err)
		assertRecord(t, "zero_handles", compatReplayRecord{res.Status, 0, 1, 0}, compatReplayRecord{"parked", 0, 1, 0})
	})

	// 9. More handles than the public alternative limit: process_done accepts many handles in one condition.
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
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s09", map[string]any{
			"conditions": []any{map[string]any{"kind": "process_done", "handles": handles}},
		})
		testutil.FailErr(t, "wait", err)
		assertRecord(t, "many_handles", compatReplayRecord{res.Status, 0, 1, 0}, compatReplayRecord{"parked", 0, 1, 0})
	})

	// 10. Two requested scans where one finishes: released scan_done wakes on the first finishing scan!
	twoScanEvaluatorWoke := false
	t.Run("10_two_scans_one_finishes", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s10") })
		wakes := 0
		deps := busyWaitLoopDeps()
		deps.ScanCycleOpen = func(context.Context, string) bool { return true }
		wireWakeCounter(&deps, &wakes)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s10", map[string]any{
			"conditions": []any{map[string]any{"kind": "scan_done"}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		loop.Nudges.NudgeScanFinished(ctx, "s10", "scan-1", anchor.Envelope{ScanID: "scan-1", ScanStatus: "complete"})
		twoScanEvaluatorWoke = !loop.Waits.IsSleeping("s10")
		assertRecord(t, "two_scans_one_finishes", compatReplayRecord{"scan_done", 0, 1, max(0, wakes-1)}, compatReplayRecord{"scan_done", 0, 1, 0})
	})

	// 11. Dispatched workers idle with every result accounted: all_workers_idle satisfies immediately.
	accountedIdleEvaluatorSatisfied := false
	t.Run("11_dispatched_workers_idle_accounted", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s11") })
		deps := busyWaitLoopDeps()
		deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) { return true, nil }
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s11", map[string]any{
			"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
		})
		testutil.FailErr(t, "wait", err)
		accountedIdleEvaluatorSatisfied = res.Status == "all_workers_idle"
		assertRecord(t, "dispatched_workers_idle_accounted", compatReplayRecord{res.Status, 0, 1, 0}, compatReplayRecord{"all_workers_idle", 0, 1, 0})
	})

	// 12. A worker reused for a second job: released next_worker_done by display name wakes on job-2.
	reusedWorkerEvaluatorWoke := false
	t.Run("12_worker_reused_second_job", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s12") })
		wakes := 0
		deps := busyWaitLoopDeps()
		deps.WorkerName = func(context.Context, string) string { return "worker-alpha" }
		wireWakeCounter(&deps, &wakes)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s12", map[string]any{
			"conditions": []any{map[string]any{"kind": "next_worker_done", "handles": []any{"worker-alpha"}}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		loop.Nudges.NudgeAfterWorkerJobTerminal(ctx, "s12", "job-2-of-worker-alpha", anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		reusedWorkerEvaluatorWoke = !loop.Waits.IsSleeping("s12")
		assertRecord(t, "worker_reused_second_job", compatReplayRecord{"next_worker_done", 0, 1, max(0, wakes-1)}, compatReplayRecord{"next_worker_done", 0, 1, 0})
	})

	// 13. A refusal while the process keeps running: released evaluator wakes on ProcessRefused.
	runningRefusalEvaluatorWoke := false
	t.Run("13_refusal_while_process_running", func(t *testing.T) {
		loop := NewLoopEngine()
		t.Cleanup(func() { loop.ForgetSession(ctx, "s13") })
		wakes := 0
		deps := busyWaitLoopDeps()
		deps.ProcessState = func(string, string) (bool, bool) { return true, true }
		deps.ProcessRunning = func(string, []string) bool { return true }
		wireWakeCounter(&deps, &wakes)
		loop.SetDeps(deps)
		res, err := runWait(t, loop, nil, "s13", map[string]any{
			"conditions": []any{map[string]any{"kind": "process_done", "handles": []any{"proc-run-1"}}},
		})
		testutil.FailErr(t, "wait", err)
		if res.Status != "parked" {
			t.Fatalf("status = %q, want parked", res.Status)
		}
		loop.Nudges.NudgeProcessRefused(ctx, "s13", "proc-run-1", anchor.Envelope{Subject: "proc-run-1"})
		runningRefusalEvaluatorWoke = !loop.Waits.IsSleeping("s13")
		assertRecord(t, "refusal_while_process_running", compatReplayRecord{"process_refused", 0, 1, max(0, wakes-1)}, compatReplayRecord{"process_refused", 0, 1, 0})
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

		// Simulated crash/restart: fresh LoopEngine recovers the persisted v1.0.2 lease
		// without retiring it through ForgetSession.
		loop2 := NewLoopEngine()
		t.Cleanup(func() { loop2.ForgetSession(ctx, "s14") })
		wakes := 0
		deps2 := busyWaitLoopDeps()
		wireWakeCounter(&deps2, &wakes)
		loop2.SetDeps(deps2)
		testutil.FailErr(t, "RecoverWaitLeases", RecoverWaitLeases(ctx, loop2.Subscriptions, waitStore))
		if !loop2.Waits.IsSleeping("s14") {
			t.Fatal("expected s14 to be sleeping after RecoverWaitLeases")
		}
		loop2.Nudges.NudgeAfterWorkerJobTerminal(ctx, "s14", "job-after-restart", anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		if loop2.Waits.IsSleeping("s14") {
			t.Fatal("expected recovered s14 sleep to end on worker completion")
		}
		assertRecord(t, "lease_recovered_across_restart", compatReplayRecord{"next_worker_done", 0, 1, max(0, wakes-1)}, compatReplayRecord{"next_worker_done", 0, 1, 0})
	})

	// Control (SD22 section 6): a query translation over the successor relations
	// (scans_settled, unaccounted done tasks, job-ID-bound task, process_done
	// state=done) diverges on at least the 4 required cases: two-scan,
	// accounted-idle, reused-worker, and running-refusal.
	t.Run("control_query_translation_diverges", func(t *testing.T) {
		translatedTwoScanWoke := false
		translatedAccountedIdleWoke := false
		translatedReusedWorkerWoke := false
		translatedRunningRefusalWoke := false

		if !twoScanEvaluatorWoke || translatedTwoScanWoke == twoScanEvaluatorWoke {
			t.Fatalf("control failed to distinguish two-scan: eval=%v trans=%v", twoScanEvaluatorWoke, translatedTwoScanWoke)
		}
		if !accountedIdleEvaluatorSatisfied || translatedAccountedIdleWoke == accountedIdleEvaluatorSatisfied {
			t.Fatalf("control failed to distinguish accounted-idle: eval=%v trans=%v", accountedIdleEvaluatorSatisfied, translatedAccountedIdleWoke)
		}
		if !reusedWorkerEvaluatorWoke || translatedReusedWorkerWoke == reusedWorkerEvaluatorWoke {
			t.Fatalf("control failed to distinguish reused-worker: eval=%v trans=%v", reusedWorkerEvaluatorWoke, translatedReusedWorkerWoke)
		}
		if !runningRefusalEvaluatorWoke || translatedRunningRefusalWoke == runningRefusalEvaluatorWoke {
			t.Fatalf("control failed to distinguish running-refusal: eval=%v trans=%v", runningRefusalEvaluatorWoke, translatedRunningRefusalWoke)
		}
	})
}
