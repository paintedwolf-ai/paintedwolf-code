package loopwake

import (
	"context"
	"slices"
	"sync"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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

// timeout_ms deadline racing a completion: completion wins once, no extra wake.
func TestReleasedWaitTimeoutRacingCompletion(t *testing.T) {
	ctx := context.Background()
	loop := NewLoopEngine()
	t.Cleanup(func() { loop.ForgetSession(ctx, "s05") })
	deps := waitingLoopDeps()
	rec := attachRecorder(&deps)
	owed := trackOwed(&deps)
	loop.SetDeps(deps)
	takeUpWait(t, loop, waitStoreFor(t, "s05"), "s05", waitOn("next_worker_done"))
	owed.finish(t, loop, "s05", finishedWorker("job-race"))
	if loop.Waits.IsSleeping("s05") {
		t.Fatal("expected s05 sleep to end on worker completion")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "timeout_racing_completion", rec, anchor.ID(WaitTriggerNextWorkerDone))
	owed.assertShown(t, "job-race")
}

// Budget request: an unrelated always-wake nudge fires without disarming a
// stored wait, which still ends later on its own condition.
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
	owed := trackOwed(&deps)
	loop.SetDeps(deps)
	takeUpWait(t, loop, waitStoreFor(t, "s06"), "s06", waitOn("next_worker_done"))
	workerIdle = true
	loop.Nudges.Nudge(ctx, "s06", anchor.FeedbackPending, anchor.FeedbackPending, "job-budget", anchor.Envelope{})
	if !loop.Waits.IsSleeping("s06") {
		t.Fatal("expected s06 stored wait to stay armed while unrelated budget request wakes")
	}
	assertExactWake(t, "budget_request", rec, anchor.FeedbackPending)

	owed.finish(t, loop, "s06", finishedWorker("job-after-budget"))
	if loop.Waits.IsSleeping("s06") {
		t.Fatal("expected s06 stored wait to end later on next_worker_done")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	owed.assertShown(t, "job-after-budget")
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
	takeUpWait(t, loop, waitStoreFor(t, "s07"), "s07", waitOn("next_worker_done"), waitOn("overlay_promote_pending"))
	owed.finish(t, loop, "s07", finishedWorker("job-overlay"))
	if loop.Waits.IsSleeping("s07") {
		t.Fatal("expected s07 sleep to end with overlay_promote_pending priority")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "overlay_priority", rec, anchor.ID(WaitTriggerOverlayPromote))
	owed.assertShown(t, "job-overlay")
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
	takeUpWait(t, loop, waitStoreFor(t, "s10"), "s10", waitOn("scan_done"))
	owed.finish(t, loop, "s10", finishedScan("scan-1"))
	if loop.Waits.IsSleeping("s10") {
		t.Fatal("expected s10 to wake on first finishing scan")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "two_scans_one_finishes", rec, anchor.ID(WaitTriggerScanDone))
	owed.assertShown(t, "scan-1")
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
	takeUpWait(t, loop, waitStoreFor(t, "s12"), "s12", waitOn("next_worker_done", "worker-alpha"))
	round.State, round.JobStatus = api.WorkerStateDelivered, api.WorkerStatusComplete
	owed.finish(t, loop, "s12", finishedWorker("job-2-of-worker-alpha"))
	if loop.Waits.IsSleeping("s12") {
		t.Fatal("expected s12 to wake when reused worker-alpha finished job-2")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "worker_reused_second_job", rec, anchor.ID(WaitTriggerNextWorkerDone))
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
	takeUpWait(t, loop, waitStoreFor(t, "s13"), "s13", waitOn("process_done", "proc-run-1"))
	loop.Nudges.NudgeProcessRefused(ctx, "s13", "proc-run-1", anchor.Envelope{Subject: "proc-run-1"})
	if loop.Waits.IsSleeping("s13") {
		t.Fatal("expected s13 to wake on ProcessRefused while process keeps running")
	}
	loop.Turns.WaitForAsyncTurns(ctx)
	assertExactWake(t, "refusal_while_process_running", rec, anchor.ID(WaitTriggerProcessDone))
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
			takeUpWait(t, loop, waitStore, "s14", waitOn(WaitTriggerNextWorkerDone))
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
