package loopwake

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func (f *queuedWaitFixture) batchResumeActive() bool {
	d := f.loop.Deliveries
	d.deliveryMu.Lock()
	defer d.deliveryMu.Unlock()
	_, active := d.batchResumes.Load("session")
	return active
}

// beginExecutorTurn opens the turn for an admitted submission, as the turn
// executor does before any in-turn observation.
func beginExecutorTurn(ctx context.Context, loop *LoopEngine, sessionID string) context.Context {
	ctx, _ = actionoutcome.BeginTurn(ctx, loop.Outcomes.For(sessionID).Turns, sessionID, uuid.NewString())
	return ctx
}

func openLeaseTurn(t *testing.T, loop *LoopEngine, sessionID, leaseID string, handoff *actionoutcome.Handoff) context.Context {
	return beginExecutorTurn(actionoutcome.WithLease(t.Context(), leaseID, handoff), loop, sessionID)
}

func TestAllWorkersIdleBatchResumeAdmissionRetryControls(t *testing.T) {
	t.Run("failed_admission_never_activates_batch_resume", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		var attempts atomic.Int32
		var activeAtRetryBoundary atomic.Bool
		retryEntered := make(chan struct{})
		bf.deps.RunWaitResume = func(ctx context.Context, _ string, delivery WaitDelivery) (*promptresult.Result, error) {
			if attempts.Add(1) > 1 {
				activeAtRetryBoundary.Store(bf.batchResumeActive())
				close(retryEntered)
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				return &promptresult.Result{}, nil
			}
			bf.signalEntered()
			select {
			case <-bf.releaseCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return nil, errors.New("admission failed before Admitted")
		}
		bf.loop.SetDeps(bf.deps)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		bf.waitEntered(t)
		if bf.batchResumeActive() {
			t.Fatal("batchResumes must not activate before delivery.Admitted() succeeds")
		}
		bf.release()
		select {
		case <-retryEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for scheduled retry attempt")
		}
		bf.drain(t)
		if got := attempts.Load(); got != 2 {
			t.Fatalf("expected initial failure plus scheduled retry (2 attempts), got %d", got)
		}
		if activeAtRetryBoundary.Load() {
			t.Fatal("batchResumes was active at retry boundary before attempt 2 called Admitted()")
		}
		if bf.batchResumeActive() {
			t.Fatal("batchResumes must remain inactive after retry completion")
		}
	})

	t.Run("cancellation_while_admission_in_flight_stops_retry", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		var attempts atomic.Int32
		bf.deps.RunWaitResume = func(ctx context.Context, _ string, _ WaitDelivery) (*promptresult.Result, error) {
			attempts.Add(1)
			bf.signalEntered()
			<-ctx.Done()
			return nil, ctx.Err()
		}
		bf.loop.SetDeps(bf.deps)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		bf.waitEntered(t)
		if bf.batchResumeActive() {
			t.Fatal("batchResumes must not activate before delivery.Admitted()")
		}

		bf.loop.StopSession(t.Context(), "session")
		bf.loop.Turns.WaitForAsyncTurns(t.Context())
		if _, stillWinner := bf.loop.Deliveries.waitWinner("session"); stillWinner {
			t.Fatal("expected waitWinner cleared after StopSession cancellation")
		}
		if bf.batchResumeActive() {
			t.Fatal("batchResumes must remain inactive after cancellation")
		}
		if bf.loop.Turns.Active("session") {
			t.Fatal("expected promptActive released after cancellation")
		}
		if got := attempts.Load(); got != 1 {
			t.Fatalf("expected cancellation to stop retry loop at 1 attempt, got %d", got)
		}
	})
}

func TestAllWorkersIdleBatchResumeOwnershipAndCleanupControls(t *testing.T) {
	t.Run("lease_replacement_preserves_unobserved_sibling_and_successor", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		records := bf.loop.Outcomes.For("session")
		var sawSuccessorLease atomic.Bool
		bf.deps.RunPrompt = func(ctx context.Context, in HostWakeActionableInput) (*promptresult.Result, error) {
			bf.prompts.Add(1)
			ctx, outcome := actionoutcome.BeginTurn(ctx, records.Turns, in.SessionID, "recovery-after-replacement")
			actionoutcome.Dispatch(ctx)
			outcome.Finish(nil, nil, "")
			return &promptresult.Result{}, nil
		}
		bf.deps.RunWaitResume = func(ctx context.Context, sessionID string, delivery WaitDelivery) (*promptresult.Result, error) {
			if delivery.LeaseID == "lease-successor" {
				sawSuccessorLease.Store(true)
				if err := delivery.Admitted(); err != nil {
					return nil, err
				}
				return &promptresult.Result{}, nil
			}
			if err := delivery.Admitted(); err != nil {
				return nil, err
			}
			bf.signalEntered()
			select {
			case <-bf.releaseCh:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			ctx = beginExecutorTurn(ctx, bf.loop, sessionID)
			finish := bf.loop.Admission.BeginPromptExecution(ctx, sessionID)
			bf.loop.Observations.ObservePrompt(ctx, sessionID)(inject.CoordinatorTurnFrame{
				ObservedWorkerResults: settledBatchResults("job-a", "job-b"), BatchWakeCount: 2,
			})
			finish()
			return &promptresult.Result{}, nil
		}
		bf.loop.SetDeps(bf.deps)
		bf.armAllWorkersIdle(t)

		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-a",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		bf.waitEntered(t)

		sibCtx, sibAct := actionoutcome.Capture(t.Context(), api.ContinuationActionFeedback)
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(sibCtx, "session", "job-b",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		sibAct.Commit(records, "session", nil)

		bf.loop.Deliveries.rememberWaitDelivery(
			t.Context(), "session", testdbseed.DefaultProjectID, "lease-successor",
			awaitstore.Condition{Kind: string(WaitTriggerNextWorkerDone), Handles: []string{"job-other"}},
			WaitLease{},
		)
		if bf.batchResumeActive() {
			t.Fatal("expected lease replacement to retire prior batchResume coverage")
		}

		bf.release()
		bf.loop.Turns.WaitForAsyncTurns(t.Context())
		if !sawSuccessorLease.Load() {
			t.Fatal("expected successor lease-successor to deliver cleanly without corruption")
		}
		if got := bf.workerFinishedSubjects(); len(got) != 1 || got[0] != "job-b" {
			t.Fatalf("expected replaced lease to recover unobserved job-b kick once, got %v", got)
		}
		if bf.prompts.Load() != 1 {
			t.Fatalf("expected 1 recovery prompt for unobserved job-b, got %d", bf.prompts.Load())
		}
		trail := bf.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 {
			t.Fatalf("unexpected defects after replacement recovery: %+v", trail.Defects)
		}
		for _, w := range trail.Wakes {
			if w.Reason == api.WakeReasonLookupFailed {
				t.Fatalf("unobserved sibling resolved LookupFailed: %+v", trail.Wakes)
			}
		}
	})

	t.Run("stale_observe_prompt_and_stale_admitted_cannot_clobber_successor", func(t *testing.T) {
		f := newQueuedWaitFixture(t)
		winner1 := f.loop.Deliveries.rememberWaitDelivery(
			t.Context(), "session", testdbseed.DefaultProjectID, "lease-1",
			awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle)}, WaitLease{},
		)
		lease1Ctx := openLeaseTurn(t, f.loop, "session", "lease-1", &actionoutcome.Handoff{})
		staleObserve := f.loop.Observations.ObservePrompt(lease1Ctx, "session")

		winner2 := f.loop.Deliveries.rememberWaitDelivery(
			t.Context(), "session", testdbseed.DefaultProjectID, "lease-2",
			awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle)}, WaitLease{},
		)
		entry2 := &activeBatchResume{leaseID: "lease-2", winner: winner2}
		testutil.FailErr(t, "admit winner2", f.loop.Deliveries.markWaitWinnerDelivered(t.Context(), "session", winner2, entry2))

		f.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-lease2",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{WorkerAttempt: 1})
		staleEntry1 := &activeBatchResume{leaseID: "lease-1", winner: winner1}
		testutil.FailErr(t, "stale winner1 admit", f.loop.Deliveries.markWaitWinnerDelivered(t.Context(), "session", winner1, staleEntry1))
		frame := inject.CoordinatorTurnFrame{ObservedWorkerResults: settledBatchResults("job-lease2"), BatchWakeCount: 1}
		staleObserve(frame)
		f.loop.Observations.ObservePrompt(t.Context(), "session")(frame)

		trail := f.loop.Outcomes.Trails()["session"]
		if len(trail.Wakes) != 1 || trail.Wakes[0].State != api.WakeStateQueued {
			t.Fatalf("stale or unleased observation released the sibling wake: %+v", trail.Wakes)
		}
		lease2Ctx := openLeaseTurn(t, f.loop, "session", "lease-2", &winner2.handoff)
		f.loop.Observations.ObservePrompt(lease2Ctx, "session")(frame)
		trail = f.loop.Outcomes.Trails()["session"]
		if len(trail.Defects) != 0 || len(trail.Wakes) != 1 || trail.Wakes[0].State != api.WakeStateRoutedToWait || trail.Wakes[0].LeaseID != "lease-2" {
			t.Fatalf("matching observation did not route the sibling to its lease: %+v", trail)
		}
		if f.batchResumeActive() {
			t.Fatal("matching observation left the batch active")
		}
	})

	t.Run("cleanup_racing_admission_leaves_no_stale_coverage", func(t *testing.T) {
		f := newQueuedWaitFixture(t)
		for range 64 {
			winner := f.loop.Deliveries.rememberWaitDelivery(
				t.Context(), "session", testdbseed.DefaultProjectID, "lease-race",
				awaitstore.Condition{Kind: string(WaitTriggerAllWorkersIdle)}, WaitLease{},
			)
			entry := &activeBatchResume{leaseID: "lease-race", winner: winner}
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				_ = f.loop.Deliveries.markWaitWinnerDelivered(t.Context(), "session", winner, entry)
			}()
			go func() {
				defer wg.Done()
				<-start
				f.loop.Deliveries.closeWinner(t.Context(), "session", api.WakeReasonSessionClosed)
			}()
			close(start)
			wg.Wait()

			f.loop.Deliveries.closeWinner(t.Context(), "session", api.WakeReasonSessionClosed)
			if _, held := f.loop.Deliveries.waitWinner("session"); held {
				t.Fatal("waitWinner remained set after cleanup racing admission")
			}
			if f.batchResumeActive() {
				t.Fatal("stale batchResumes survived cleanup racing admission")
			}
		}
	})
}

func TestBatchSettlementPreservesLateAndUnmatchedClaims(t *testing.T) {
	f := newQueuedWaitFixture(t)
	const session = "parent"
	const lease = "resume"
	deliveries := f.loop.Deliveries
	winner := deliveries.rememberWaitDelivery(t.Context(), session, testdbseed.DefaultProjectID, lease, awaitstore.Condition{Kind: awaitstore.AllWorkersIdle}, WaitLease{})
	entry := &activeBatchResume{leaseID: lease, winner: winner}
	testutil.FailErr(t, "admit lease", deliveries.markWaitWinnerDelivered(t.Context(), session, winner, entry))
	ctx := t.Context()
	observe := f.loop.Observations.ObservePrompt(openLeaseTurn(t, f.loop, session, lease, &winner.handoff), session)
	route := func(seq uint64, job string, attempt int) {
		ticket := f.loop.Outcomes.For(session).Receive(ctx, session, seq, string(anchor.WorkerTaskFinished))
		pending := pendingLoopWake{seq: seq, ticket: ticket, wake: anchor.WorkerTaskFinished, completingJobID: job, env: anchor.Envelope{WorkerAttempt: attempt}}
		if !deliveries.retainBatchCompletion(session, pending) {
			t.Fatal("active lease refused worker")
		}
	}
	route(1, "current", 1)
	route(2, "stale", 2)
	route(3, "unknown", 0)
	count, claims := deliveries.BatchSnapshot(session, lease)
	route(4, "late", 1)
	_, current := claims[awaitstore.WorkerClaim{JobID: "current", Attempt: 1}]
	_, stale := claims[awaitstore.WorkerClaim{JobID: "stale", Attempt: 2}]
	if !current || !stale || count != 3 || len(claims) != 2 {
		t.Fatalf("snapshot (%d,%v)", count, claims)
	}
	observe(inject.CoordinatorTurnFrame{ObservedWorkerResults: settledBatchResults("current", "stale", "unknown", "late"), BatchWakeCount: count})
	omitted := deliveries.takeRecoveryBatchWakes(session, entry)
	if len(omitted) != 3 {
		t.Fatalf("omitted %d tickets", len(omitted))
	}
	for index, item := range omitted {
		if item.seq != uint64(index+2) {
			t.Fatalf("wrong redelivery order at %d: %d", index, item.seq)
		}
		item.ticket.Record(api.WakeStateDelivered, "", "successor", "")
	}
	trail := f.loop.Outcomes.Trails()[session]
	if len(trail.Defects) != 0 || len(trail.Wakes) != 4 || trail.Wakes[0].State != api.WakeStateRoutedToWait || trail.Wakes[0].LeaseID != lease {
		t.Fatalf("retired wrong claim: %+v", trail)
	}
}
