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
	bus.SetSessions(testutil.ChatSession)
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

	f.deps.ParentWorkerReading = deliveringParentReading(func() []string {
		mu.Lock()
		defer mu.Unlock()
		var owed []string
		for jobID, running := range inFlight {
			if running {
				owed = append(owed, jobID)
			}
		}
		return owed
	})
	f.deps.WorkerName = func(_ context.Context, jobID string) string {
		mu.Lock()
		defer mu.Unlock()
		if st, ok := jobs[jobID]; ok {
			return st.worker
		}
		return ""
	}
	f.deps.ObserveCompletion = observeOwed(completionOwed)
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
		nil, SleepMoverHost, SleepHoldExplicitWait)
	f.loop.Waits.MarkWaitCalled("session")
	if f.loop.Waits.OnTurnComplete(t.Context(), "session", UserTurnFacts()) != UserTurnContinues {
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
	bus.SetSessions(testutil.ChatSession)
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "LoadRegistryFromConfigRoot", err)
	anchor.SetDefaultRegistry(reg)
	bus.SetRegistry(reg)

	f.deps.ObserveCompletion = observeOwed(func(_ context.Context, _ string, jobID string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return owed[jobID], nil
	})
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
			observation, err := f.deps.ObserveCompletion(t.Context(), "session", subject)
			return err == nil && !observation.Owed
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
	bus.SetSessions(testutil.ChatSession)
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "LoadRegistryFromConfigRoot", err)
	anchor.SetDefaultRegistry(reg)
	bus.SetRegistry(reg)

	f.deps.WorkerName = func(_ context.Context, _ string) string { return "app-builder" }
	f.deps.ObserveCompletion = observeOwed(func(_ context.Context, _ string, jobID string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return owed[jobID], nil
	})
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
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone}, nil, SleepMoverHost, SleepHoldExplicitWait)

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
			observation, err := f.deps.ObserveCompletion(t.Context(), "session", subject)
			return err == nil && !observation.Owed
		}
		return false
	}
	if staged := kicks.TakePendingKickIDUnless("session", skip); staged != "" {
		t.Fatalf("settled completion staged a stale kick %q after valid wake", staged)
	}
}

type br07PropertyCoverage struct {
	owedNoWait       int
	settledAfterWake int
	staleSuppressed  int
}

type br07PropertyHarness struct {
	f                   *queuedWaitFixture
	mu                  sync.Mutex
	jobIDs              []string
	byID                map[string]*br07JobState
	byWorker            map[string]string
	kicks               *kick.KickEngine
	bus                 *anchor.Bus
	completions         int
	wakeRows            []WaitDelivery
	wakeOwedAtAdmission []bool
	queuedKicks         map[string]bool
	waitParked          bool
	pendingWakesByJob   map[string]bool
	cov                 *br07PropertyCoverage
}

func newBR07PropertyHarness(t *testing.T, reg *anchor.Registry, cov *br07PropertyCoverage) *br07PropertyHarness {
	t.Helper()
	jobs := []*br07JobState{
		{worker: "worker-0", disposition: "pending"},
		{worker: "worker-1", disposition: "none"},
		{worker: "worker-2", disposition: "pending"},
	}
	kicks := &kick.KickEngine{}
	bus := anchor.NewBus(kicks)
	bus.SetSessions(testutil.ChatSession)
	bus.SetRegistry(reg)
	h := &br07PropertyHarness{
		f:      newQueuedWaitFixture(t),
		jobIDs: []string{"job-0", "job-1", "job-2"},
		byID: map[string]*br07JobState{
			"job-0": jobs[0], "job-1": jobs[1], "job-2": jobs[2],
		},
		byWorker: map[string]string{
			"worker-0": "job-0", "worker-1": "job-1", "worker-2": "job-2",
		},
		kicks:             kicks,
		bus:               bus,
		queuedKicks:       map[string]bool{},
		pendingWakesByJob: map[string]bool{},
		cov:               cov,
	}
	h.f.deps.ParentWorkerReading = deliveringParentReading(func() []string {
		h.mu.Lock()
		defer h.mu.Unlock()
		var owed []string
		for _, id := range h.jobIDs {
			if !h.byID[id].finished {
				owed = append(owed, id)
			}
		}
		return owed
	})
	h.f.deps.WorkerName = func(_ context.Context, jobID string) string {
		h.mu.Lock()
		defer h.mu.Unlock()
		if st, ok := h.byID[jobID]; ok {
			return st.worker
		}
		return ""
	}
	h.f.deps.ObserveCompletion = observeOwed(h.completionOwed)
	h.f.deps.QueueInform = func(ctx context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
		h.bus.Emit(ctx, sessionID, inform, env)
	}
	h.f.deps.RunWaitResume = func(_ context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
		h.mu.Lock()
		if delivery.Condition.Kind == string(WaitTriggerNextWorkerDone) && delivery.Condition.Outcome == "satisfied" {
			h.wakeRows = append(h.wakeRows, delivery)
			var jid string
			if len(delivery.Condition.Handles) > 0 {
				jid = h.byWorker[delivery.Condition.Handles[0]]
				if jid == "" {
					jid = delivery.Condition.Handles[0]
				}
			}
			owedNow := false
			if st, ok := h.byID[jid]; ok {
				owedNow = st.owed()
			}
			h.wakeOwedAtAdmission = append(h.wakeOwedAtAdmission, owedNow)
			h.pendingWakesByJob[jid] = true
		}
		h.waitParked = false
		h.mu.Unlock()
		return &promptresult.Result{}, delivery.Admitted()
	}
	h.f.loop.SetDeps(h.f.deps)
	return h
}

func (h *br07PropertyHarness) completionOwed(_ context.Context, _ string, jobID string) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st, ok := h.byID[jobID]
	return !ok || st.owed(), nil
}

func (h *br07PropertyHarness) openTurnAndVerifyStaging(t *testing.T, seed uint64, step int) {
	t.Helper()
	skip := func(id, subject string) bool {
		if anchor.SameInform(id, anchor.WorkerTaskFinished) && subject != "" {
			owed, err := h.completionOwed(t.Context(), "session", subject)
			return err == nil && !owed
		}
		return false
	}
	h.mu.Lock()
	expectedStaged := map[string]bool{}
	for qid, isQueued := range h.queuedKicks {
		if !isQueued {
			continue
		}
		if h.byID[qid].owed() {
			expectedStaged[qid] = true
		} else {
			h.cov.staleSuppressed++
			if h.pendingWakesByJob[qid] {
				h.cov.settledAfterWake++
			}
		}
	}
	h.mu.Unlock()

	actualStaged := map[string]bool{}
	for range kick.MaxQueuedGuidance + 1 {
		id := h.kicks.TakePendingKickIDUnless("session", skip)
		if id == "" {
			break
		}
		subj := h.kicks.StagedSubject("session")
		if anchor.SameInform(id, anchor.WorkerTaskFinished) && subj != "" {
			actualStaged[subj] = true
		}
		h.kicks.DropKickSubject("session", id, subj)
	}
	for qid := range h.queuedKicks {
		h.queuedKicks[qid] = false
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

func runBR07InvariantI8Seed(t *testing.T, reg *anchor.Registry, seed uint64, cov *br07PropertyCoverage) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, seed*31+7))
	h := newBR07PropertyHarness(t, reg, cov)

	for step := range 18 {
		op := rng.IntN(6)
		jid := h.jobIDs[rng.IntN(len(h.jobIDs))]
		switch op {
		case 0: // finish
			h.mu.Lock()
			alreadyFinished := h.byID[jid].finished
			if !alreadyFinished {
				h.byID[jid].finished = true
				h.completions++
				if !h.waitParked && h.byID[jid].owed() {
					cov.owedNoWait++
				}
			}
			h.mu.Unlock()
			if !alreadyFinished {
				h.mu.Lock()
				if h.byID[jid].owed() {
					h.bus.Emit(t.Context(), "session", anchor.WorkerTaskFinished, anchor.Envelope{Subject: jid})
					h.queuedKicks[jid] = true
				}
				h.mu.Unlock()
				h.f.loop.Nudges.NudgeAfterWorkerJobTerminal(
					t.Context(), "session", jid,
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{Subject: jid},
				)
				h.f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "session", jid)
				h.f.loop.Turns.WaitForAsyncTurns(t.Context())
			}
		case 1: // acknowledge
			h.mu.Lock()
			if h.byID[jid].finished {
				h.byID[jid].acknowledged = true
			}
			h.mu.Unlock()
		case 2: // land
			h.mu.Lock()
			if h.byID[jid].finished && h.byID[jid].disposition == "pending" {
				h.byID[jid].disposition = "landed"
			}
			h.mu.Unlock()
		case 3: // reject
			h.mu.Lock()
			if h.byID[jid].finished && h.byID[jid].disposition == "pending" {
				h.byID[jid].disposition = "rejected"
			}
			h.mu.Unlock()
		case 4: // park wait
			h.mu.Lock()
			alreadyParked := h.waitParked
			h.mu.Unlock()
			if !alreadyParked {
				deadline := time.Now().Add(time.Hour)
				_, armErr := h.f.store.Arm(t.Context(), awaitstore.Lease{
					SessionID: "session", ProjectID: testdbseed.DefaultProjectID,
					ToolCallID: fmt.Sprintf("wait-%d-%d", seed, step), ProfileID: "coordinator", Deadline: deadline,
					Conditions: []awaitstore.Condition{{Kind: string(WaitTriggerNextWorkerDone)}},
				})
				if armErr == nil {
					h.f.loop.Waits.EnterSleep(t.Context(), "session", deadline, "wait",
						[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone}, nil, SleepMoverHost, SleepHoldExplicitWait)
					h.mu.Lock()
					h.waitParked = true
					h.mu.Unlock()
				}
			}
		case 5: // open turn (kick staging boundary)
			h.openTurnAndVerifyStaging(t, seed, step)
		}
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.wakeRows) > h.completions {
		t.Fatalf("seed=%d: next_worker_done (satisfied) wakes (%d) outnumbered completions (%d)", seed, len(h.wakeRows), h.completions)
	}
	for i, owedAtWake := range h.wakeOwedAtAdmission {
		if !owedAtWake {
			t.Fatalf("seed=%d wake[%d]: next_worker_done (satisfied) named a completion NOT owed at wake admission: %+v",
				seed, i, h.wakeRows[i].Condition)
		}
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

	var cov br07PropertyCoverage
	for seed := uint64(1); seed <= 60; seed++ {
		t.Run(fmt.Sprintf("seed-%d", seed), func(t *testing.T) {
			runBR07InvariantI8Seed(t, reg, seed, &cov)
		})
	}

	if cov.owedNoWait == 0 {
		t.Fatal("generated sequences never exercised owed completion with no parked wait")
	}
	if cov.settledAfterWake == 0 {
		t.Fatal("generated sequences never exercised completion settled between valid wake and kick staging")
	}
	if cov.staleSuppressed == 0 {
		t.Fatal("generated sequences never exercised stale kick suppression")
	}
	t.Logf("property coverage across 60 seeds: owed_no_wait=%d settled_after_wake=%d stale_suppressed=%d",
		cov.owedNoWait, cov.settledAfterWake, cov.staleSuppressed)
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
	f.deps.ObserveCompletion = observeOwed(func(_ context.Context, _ string, _ string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		if readErr != nil {
			return true, readErr
		}
		return job.owed(), nil
	})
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
		[]WaitTrigger{WaitTriggerTimer, WaitTriggerNextWorkerDone}, nil, SleepMoverHost, SleepHoldExplicitWait)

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
