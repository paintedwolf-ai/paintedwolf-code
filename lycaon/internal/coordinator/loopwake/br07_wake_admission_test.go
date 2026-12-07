package loopwake

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type br07JobState struct {
	worker          string
	finished        bool
	disposition     string // pending, landed, rejected, shelved, none
	acknowledged    bool
	decisionPending bool
}

func (j br07JobState) owed() bool {
	if j.decisionPending {
		return true
	}
	if j.disposition == "pending" {
		return true
	}
	return !j.acknowledged
}

// TestBR07Rows29To43StaleCompletionReplay reproduces rows 29-43 of the incident
// session: researcher finishes while coordinator is active, coordinator
// acknowledges researcher while book-downloader is still running, coordinator
// parks wait(next_worker_done), and researcher's queued completion drains.
// Expected: researcher's already-acknowledged completion neither ends the
// parked wait nor produces a kick; only book-downloader's completion wakes the
// wait once (next_worker_done (satisfied)) and stages its kick.
func TestBR07Rows29To43StaleCompletionReplay(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var mu sync.Mutex
	var deliveries []WaitDelivery
	inFlight := map[string]bool{"job-books": true}
	jobs := map[string]*br07JobState{
		"job-research": {worker: "researcher", disposition: "none", acknowledged: false},
		"job-books":    {worker: "book-downloader", disposition: "pending", acknowledged: false},
	}

	kicks := &kick.KickEngine{}
	bus := anchor.NewBus(kicks)
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "LoadRegistryFromConfigRoot", err)
	anchor.SetDefaultRegistry(reg)
	bus.SetRegistry(reg)

	completionOwed := func(_ context.Context, _ string, jobID string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		st, ok := jobs[jobID]
		return !ok || st.owed(), nil
	}

	f.deps.WorkerCycleIdle = func(_ context.Context, _ *api.Session, excludingJobID string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		for jobID, running := range inFlight {
			if running && jobID != excludingJobID {
				return false, nil
			}
		}
		return true, nil
	}
	f.deps.WorkerName = func(_ context.Context, jobID string) string {
		mu.Lock()
		defer mu.Unlock()
		if st, ok := jobs[jobID]; ok {
			return st.worker
		}
		return ""
	}
	f.deps.CompletionOwed = completionOwed
	f.deps.QueueInform = func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
		bus.Emit(ctx, sessionID, inform, env)
	}
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		mu.Lock()
		deliveries = append(deliveries, delivery)
		mu.Unlock()
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)

	// Coordinator is executing a turn; researcher finishes and queues its wake + kick.
	finish := f.loop.Admission.BeginPromptExecution(t.Context(), "session")
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-research",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{Subject: "job-research"},
	)

	// Row 29 (21:14:47): coordinator acknowledges researcher's result (no longer owed).
	mu.Lock()
	jobs["job-research"].acknowledged = true
	mu.Unlock()

	// Row 38 (21:14:59.019): coordinator parks wait(next_worker_done) for book-downloader.
	deadline := time.Now().Add(time.Hour)
	_, err = f.store.Arm(t.Context(), awaitstore.Lease{
		SessionID: "session", ProjectID: testdbseed.DefaultProjectID,
		ToolCallID: "wait-books", ProfileID: "coordinator", Deadline: deadline,
		Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerNextWorkerDone)}},
	})
	testutil.FailErr(t, "arm wait", err)
	f.loop.Waits.EnterSleep(t.Context(), "session", deadline, "books",
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone, WaitTriggerAllWorkersIdle},
		nil, SleepMoverHost)
	f.loop.Waits.MarkWaitCalled("session")
	if f.loop.Waits.OnTurnComplete(t.Context(), "session", false) != UserTurnContinues {
		t.Fatal("wait settled the visible turn")
	}

	// Coordinator turn ends; queued researcher completion drains.
	f.drain(t, finish)

	mu.Lock()
	afterStale := append([]WaitDelivery(nil), deliveries...)
	mu.Unlock()
	if len(afterStale) != 0 {
		t.Fatalf("stale acknowledged researcher completion ended parked wait: got %d wake(s): %+v", len(afterStale), afterStale)
	}
	if !f.loop.Waits.IsSleeping("session") {
		t.Fatal("stale completion broke sleep while book-downloader was still running")
	}
	_, active, err := f.store.ForSession(t.Context(), "session")
	testutil.FailErr(t, "read wait lease", err)
	if !active {
		t.Fatal("stale completion settled durable wait lease")
	}

	// Now book-downloader finishes; this owed completion wakes the parked wait once.
	mu.Lock()
	inFlight["job-books"] = false
	mu.Unlock()
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-books",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{Subject: "job-books"},
	)
	f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "session", "job-books")
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	mu.Lock()
	got := append([]WaitDelivery(nil), deliveries...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("total wakes = %d, want 1: %+v", len(got), got)
	}
	if got[0].Condition.Kind != string(WaitTriggerNextWorkerDone) || got[0].Condition.Outcome != "satisfied" ||
		!slices.Equal(got[0].Condition.Handles, []string{"book-downloader"}) {
		t.Fatalf("wake condition = %+v, want next_worker_done (satisfied) for book-downloader", got[0].Condition)
	}
	t.Logf("wake_row: kind=%s outcome=%s handles=%v", got[0].Condition.Kind, got[0].Condition.Outcome, got[0].Condition.Handles)

	// At turn opening (kick staging), researcher's stale kick is suppressed.
	skip := func(id, subject string) bool {
		if anchor.SameInform(id, anchor.WorkerTaskFinished) && subject != "" {
			owed, err := completionOwed(t.Context(), "session", subject)
			return err == nil && !owed
		}
		return false
	}
	if staged := kicks.TakePendingKickIDUnless("session", skip); staged != "" {
		if subj := kicks.StagedSubject("session"); subj == "job-research" {
			t.Fatalf("stale researcher kick was staged at turn opening: id=%q subject=%q", staged, subj)
		}
	}
}

// TestBR07Decision003OwedCompletionWithNoParkedWaitStagesKick verifies Decision 003:
// an owed completion with no parked wait stages a kick at turn opening and
// produces zero next_worker_done (satisfied) wait wakes.
func TestBR07Decision003OwedCompletionWithNoParkedWaitStagesKick(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var mu sync.Mutex
	var deliveries []WaitDelivery
	owed := map[string]bool{"job-solo": true}

	kicks := &kick.KickEngine{}
	bus := anchor.NewBus(kicks)
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "LoadRegistryFromConfigRoot", err)
	anchor.SetDefaultRegistry(reg)
	bus.SetRegistry(reg)

	f.deps.CompletionOwed = func(_ context.Context, _ string, jobID string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return owed[jobID], nil
	}
	f.deps.QueueInform = func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
		bus.Emit(ctx, sessionID, inform, env)
	}
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		mu.Lock()
		deliveries = append(deliveries, delivery)
		mu.Unlock()
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)

	// No wait is parked; worker completes while owed.
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-solo",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{Subject: "job-solo"},
	)
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	mu.Lock()
	gotDeliveries := len(deliveries)
	mu.Unlock()
	if gotDeliveries != 0 {
		t.Fatalf("wait wakes with no parked wait = %d, want 0", gotDeliveries)
	}

	skip := func(id, subject string) bool {
		if anchor.SameInform(id, anchor.WorkerTaskFinished) && subject != "" {
			owed, err := f.deps.CompletionOwed(t.Context(), "session", subject)
			return err == nil && !owed
		}
		return false
	}
	stagedID := kicks.TakePendingKickIDUnless("session", skip)
	if !anchor.SameInform(stagedID, anchor.WorkerTaskFinished) {
		t.Fatalf("staged kick = %q, want worker.task.finished", stagedID)
	}
	if subj := kicks.StagedSubject("session"); subj != "job-solo" {
		t.Fatalf("staged subject = %q, want job-solo", subj)
	}
}

// TestBR07Decision003SettledBetweenValidWakeAndKickStaging verifies Decision 003:
// a completion that is owed at wake admission ends the parked wait (valid wake),
// and if settled before kick staging, its kick is suppressed at staging.
func TestBR07Decision003SettledBetweenValidWakeAndKickStaging(t *testing.T) {
	f := newQueuedWaitFixture(t)
	var mu sync.Mutex
	var deliveries []WaitDelivery
	owed := map[string]bool{"job-app": true}

	kicks := &kick.KickEngine{}
	bus := anchor.NewBus(kicks)
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "LoadRegistryFromConfigRoot", err)
	anchor.SetDefaultRegistry(reg)
	bus.SetRegistry(reg)

	f.deps.WorkerName = func(_ context.Context, _ string) string { return "app-builder" }
	f.deps.CompletionOwed = func(_ context.Context, _ string, jobID string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return owed[jobID], nil
	}
	f.deps.QueueInform = func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
		bus.Emit(ctx, sessionID, inform, env)
	}
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		mu.Lock()
		deliveries = append(deliveries, delivery)
		mu.Unlock()
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)

	// Park wait(next_worker_done).
	deadline := time.Now().Add(time.Hour)
	_, err = f.store.Arm(t.Context(), awaitstore.Lease{
		SessionID: "session", ProjectID: testdbseed.DefaultProjectID,
		ToolCallID: "wait-app", ProfileID: "coordinator", Deadline: deadline,
		Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerNextWorkerDone)}},
	})
	testutil.FailErr(t, "arm wait", err)
	f.loop.Waits.EnterSleep(t.Context(), "session", deadline, "app",
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone}, nil, SleepMoverHost)

	// Queue kick for the completion and admit the wake while job-app is still owed.
	bus.Emit(t.Context(), "session", anchor.WorkerTaskFinished, anchor.Envelope{Subject: "job-app"})
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-app",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{Subject: "job-app"},
	)
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	mu.Lock()
	got := append([]WaitDelivery(nil), deliveries...)
	mu.Unlock()
	if len(got) != 1 || got[0].Condition.Kind != string(WaitTriggerNextWorkerDone) || got[0].Condition.Outcome != "satisfied" {
		t.Fatalf("expected 1 valid next_worker_done (satisfied) wake, got %+v", got)
	}

	// Settle (land + acknowledge) job-app BEFORE kick staging.
	mu.Lock()
	owed["job-app"] = false
	mu.Unlock()

	skip := func(id, subject string) bool {
		if anchor.SameInform(id, anchor.WorkerTaskFinished) && subject != "" {
			owed, err := f.deps.CompletionOwed(t.Context(), "session", subject)
			return err == nil && !owed
		}
		return false
	}
	if staged := kicks.TakePendingKickIDUnless("session", skip); staged != "" {
		t.Fatalf("settled completion staged a stale kick %q after valid wake", staged)
	}
}

// TestBR07SameCompletionAndInvariantI8Property runs generated sequences of
// {finish, acknowledge, land, reject, park wait, open turn} and proves:
//   - I8: next_worker_done (satisfied) wake rows never outnumber completions,
//     and every such row names a completion owed at wake admission.
//   - Same completion (Decision 003): wake admission and kick staging evaluate
//     the same obligation for the same job at their respective decision points,
//     covering owed-with-no-wait, settled-between-wake-and-staging, and stale-replay.
func TestBR07SameCompletionAndInvariantI8Property(t *testing.T) {
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "LoadRegistryFromConfigRoot", err)
	anchor.SetDefaultRegistry(reg)

	var seenOwedNoWait, seenSettledAfterWake, seenStaleSuppressed int

	for seed := uint64(1); seed <= 60; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewPCG(seed, seed*31+7))
			f := newQueuedWaitFixture(t)
			var mu sync.Mutex

			jobs := []*br07JobState{
				{worker: "worker-0", disposition: "pending"},
				{worker: "worker-1", disposition: "none"},
				{worker: "worker-2", disposition: "pending"},
			}
			jobIDs := []string{"job-0", "job-1", "job-2"}
			byID := map[string]*br07JobState{
				"job-0": jobs[0],
				"job-1": jobs[1],
				"job-2": jobs[2],
			}
			byWorker := map[string]string{
				"worker-0": "job-0",
				"worker-1": "job-1",
				"worker-2": "job-2",
			}

			kicks := &kick.KickEngine{}
			bus := anchor.NewBus(kicks)
			bus.SetRegistry(reg)

			var completions int
			var wakeRows []WaitDelivery
			var wakeOwedAtAdmission []bool
			queuedKicks := map[string]bool{}
			waitParked := false
			var pendingWakesByJob = map[string]bool{}

			completionOwed := func(_ context.Context, _ string, jobID string) (bool, error) {
				mu.Lock()
				defer mu.Unlock()
				st, ok := byID[jobID]
				return !ok || st.owed(), nil
			}

			f.deps.WorkerCycleIdle = func(_ context.Context, _ *api.Session, excludingJobID string) (bool, error) {
				mu.Lock()
				defer mu.Unlock()
				for _, id := range jobIDs {
					if !byID[id].finished && id != excludingJobID {
						return false, nil
					}
				}
				return true, nil
			}
			f.deps.WorkerName = func(_ context.Context, jobID string) string {
				mu.Lock()
				defer mu.Unlock()
				if st, ok := byID[jobID]; ok {
					return st.worker
				}
				return ""
			}
			f.deps.CompletionOwed = completionOwed
			f.deps.QueueInform = func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
				bus.Emit(ctx, sessionID, inform, env)
			}
			f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
				mu.Lock()
				if delivery.Condition.Kind == string(WaitTriggerNextWorkerDone) && delivery.Condition.Outcome == "satisfied" {
					wakeRows = append(wakeRows, delivery)
					var jid string
					if len(delivery.Condition.Handles) > 0 {
						jid = byWorker[delivery.Condition.Handles[0]]
						if jid == "" {
							jid = delivery.Condition.Handles[0]
						}
					}
					owedNow := false
					if st, ok := byID[jid]; ok {
						owedNow = st.owed()
					}
					wakeOwedAtAdmission = append(wakeOwedAtAdmission, owedNow)
					pendingWakesByJob[jid] = true
				}
				waitParked = false
				mu.Unlock()
				return &promptresult.Result{}, delivery.Admitted()
			}
			f.loop.SetDeps(f.deps)

			for step := range 18 {
				op := rng.IntN(6)
				idx := rng.IntN(len(jobIDs))
				jid := jobIDs[idx]

				switch op {
				case 0: // finish
					mu.Lock()
					alreadyFinished := byID[jid].finished
					if !alreadyFinished {
						byID[jid].finished = true
						completions++
						if !waitParked && byID[jid].owed() {
							seenOwedNoWait++
						}
					}
					mu.Unlock()
					if !alreadyFinished {
						// Queue kick with job identity, then deliver wake.
						mu.Lock()
						if byID[jid].owed() {
							bus.Emit(t.Context(), "session", anchor.WorkerTaskFinished, anchor.Envelope{Subject: jid})
							queuedKicks[jid] = true
						}
						mu.Unlock()
						f.loop.Nudges.NudgeAfterWorkerJobTerminal(
							t.Context(), "session", jid,
							anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{Subject: jid},
						)
						f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "session", jid)
						f.loop.Turns.WaitForAsyncTurns(t.Context())
					}

				case 1: // acknowledge
					mu.Lock()
					if byID[jid].finished {
						byID[jid].acknowledged = true
					}
					mu.Unlock()

				case 2: // land
					mu.Lock()
					if byID[jid].finished && byID[jid].disposition == "pending" {
						byID[jid].disposition = "landed"
					}
					mu.Unlock()

				case 3: // reject
					mu.Lock()
					if byID[jid].finished && byID[jid].disposition == "pending" {
						byID[jid].disposition = "rejected"
					}
					mu.Unlock()

				case 4: // park wait
					mu.Lock()
					alreadyParked := waitParked
					mu.Unlock()
					if !alreadyParked {
						deadline := time.Now().Add(time.Hour)
						_, armErr := f.store.Arm(t.Context(), awaitstore.Lease{
							SessionID: "session", ProjectID: testdbseed.DefaultProjectID,
							ToolCallID: fmt.Sprintf("wait-%d-%d", seed, step), ProfileID: "coordinator", Deadline: deadline,
							Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerNextWorkerDone)}},
						})
						if armErr == nil {
							f.loop.Waits.EnterSleep(t.Context(), "session", deadline, "wait",
								[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone}, nil, SleepMoverHost)
							mu.Lock()
							waitParked = true
							mu.Unlock()
						}
					}

				case 5: // open turn (kick staging boundary)
					skip := func(id, subject string) bool {
						if anchor.SameInform(id, anchor.WorkerTaskFinished) && subject != "" {
							owed, err := completionOwed(t.Context(), "session", subject)
							return err == nil && !owed
						}
						return false
					}
					// Snapshot expected staged subjects before staging.
					mu.Lock()
					expectedStaged := map[string]bool{}
					for qid, isQueued := range queuedKicks {
						if !isQueued {
							continue
						}
						if byID[qid].owed() {
							expectedStaged[qid] = true
						} else {
							seenStaleSuppressed++
							if pendingWakesByJob[qid] {
								seenSettledAfterWake++
							}
						}
					}
					mu.Unlock()

					actualStaged := map[string]bool{}
					for range kick.MaxQueuedGuidance + 1 {
						id := kicks.TakePendingKickIDUnless("session", skip)
						if id == "" {
							break
						}
						subj := kicks.StagedSubject("session")
						if anchor.SameInform(id, anchor.WorkerTaskFinished) && subj != "" {
							actualStaged[subj] = true
						}
						kicks.DropKickSubject("session", id, subj)
					}
					for qid := range queuedKicks {
						queuedKicks[qid] = false
					}
					for qid, want := range expectedStaged {
						if want && !actualStaged[qid] {
							t.Fatalf("seed=%d step=%d: owed queued kick %s was not staged", seed, step, qid)
						}
					}
					for qid := range actualStaged {
						if !expectedStaged[qid] {
							t.Fatalf("seed=%d step=%d: non-owed kick %s was staged at turn opening", seed, step, qid)
						}
					}
				}
			}

			// Assert I8 across the entire sequence.
			mu.Lock()
			if len(wakeRows) > completions {
				t.Fatalf("seed=%d: next_worker_done (satisfied) wakes (%d) outnumbered completions (%d)", seed, len(wakeRows), completions)
			}
			for i, owedAtWake := range wakeOwedAtAdmission {
				if !owedAtWake {
					t.Fatalf("seed=%d wake[%d]: next_worker_done (satisfied) named a completion NOT owed at wake admission: %+v",
						seed, i, wakeRows[i].Condition)
				}
			}
			mu.Unlock()
		})
	}

	if seenOwedNoWait == 0 {
		t.Fatal("generated sequences never exercised owed completion with no parked wait")
	}
	if seenSettledAfterWake == 0 {
		t.Fatal("generated sequences never exercised completion settled between valid wake and kick staging")
	}
	if seenStaleSuppressed == 0 {
		t.Fatal("generated sequences never exercised stale kick suppression")
	}
	t.Logf("property coverage across 60 seeds: owed_no_wait=%d settled_after_wake=%d stale_suppressed=%d",
		seenOwedNoWait, seenSettledAfterWake, seenStaleSuppressed)
}

// TestBR07WakeAdmissionTransientReadFailureThenRecoveryWithOpenDecision verifies
// that a transient live-state read failure at wake admission preserves the wake
// obligation for retry (neither discarding it nor settling the parked wait on
// unavailable state), and AUTOMATICALLY retries and delivers the wake once the
// read recovers with an open decision — even when the coordinator is already
// asleep and this is the final worker (no manual DrainPending, no second
// completion, and no user message).
func TestBR07WakeAdmissionTransientReadFailureThenRecoveryWithOpenDecision(t *testing.T) {
	f := newQueuedWaitFixture(t)
	f.loop.Nudges.retryBaseDelay = 10 * time.Millisecond
	var mu sync.Mutex
	var deliveries []WaitDelivery
	woke := make(chan struct{}, 1)
	readErr := context.DeadlineExceeded
	job := &br07JobState{
		worker:          "builder",
		finished:        true,
		disposition:     "landed",
		acknowledged:    true,
		decisionPending: true,
	}

	f.deps.WorkerName = func(_ context.Context, _ string) string { return job.worker }
	f.deps.CompletionOwed = func(_ context.Context, _ string, _ string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if readErr != nil {
			return true, readErr
		}
		return job.owed(), nil
	}
	f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		mu.Lock()
		deliveries = append(deliveries, delivery)
		mu.Unlock()
		select {
		case woke <- struct{}{}:
		default:
		}
		return &promptresult.Result{}, delivery.Admitted()
	}
	f.loop.SetDeps(f.deps)

	// Park wait(next_worker_done): coordinator is already asleep and this is the final worker.
	deadline := time.Now().Add(time.Hour)
	_, err := f.store.Arm(t.Context(), awaitstore.Lease{
		SessionID: "session", ProjectID: testdbseed.DefaultProjectID,
		ToolCallID: "wait-decision", ProfileID: "coordinator", Deadline: deadline,
		Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerNextWorkerDone)}},
	})
	testutil.FailErr(t, "arm wait", err)
	f.loop.Waits.EnterSleep(t.Context(), "session", deadline, "decision",
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone}, nil, SleepMoverHost)

	// 1. Transient decision-store read failure: wake is deferred/preserved and
	// automatic retry is scheduled; wait is NOT settled on unavailable state.
	f.loop.Nudges.NudgeAfterWorkerJobTerminal(
		t.Context(), "session", "job-open-decision",
		anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{Subject: "job-open-decision"},
	)
	f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "session", "job-open-decision")
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	mu.Lock()
	duringErr := len(deliveries)
	mu.Unlock()
	if duringErr != 0 || f.prompts.Load() != 0 {
		t.Fatalf("wake fired during read error: deliveries=%d prompts=%d", duringErr, f.prompts.Load())
	}
	if !f.loop.Waits.IsSleeping("session") {
		t.Fatal("transient read error broke sleep")
	}
	if !f.loop.Nudges.HasPendingLoopWakes("session") {
		t.Fatal("transient read error permanently discarded the wake instead of preserving it for retry")
	}

	// 2. Decision store recovers with an open decision: do NOT call DrainPending,
	// do NOT inject a second completion or user message. The scheduled retry
	// automatically wakes the asleep coordinator and settles the parked wait once.
	mu.Lock()
	readErr = nil
	mu.Unlock()

	select {
	case <-woke:
	case <-time.After(2 * time.Second):
		t.Fatal("asleep coordinator was not automatically woken after transient read failure recovered")
	}
	f.loop.Turns.WaitForAsyncTurns(t.Context())

	mu.Lock()
	got := append([]WaitDelivery(nil), deliveries...)
	mu.Unlock()
	if len(got) != 1 || got[0].Condition.Kind != string(WaitTriggerNextWorkerDone) ||
		got[0].Condition.Outcome != "satisfied" || !slices.Equal(got[0].Condition.Handles, []string{"builder"}) {
		t.Fatalf("after automatic recovery: deliveries = %+v, want 1 next_worker_done (satisfied) for builder", got)
	}
}
