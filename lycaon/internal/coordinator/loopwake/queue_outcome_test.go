package loopwake

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestClaimRequeuesOnlyInItsOriginalGeneration(t *testing.T) {
	for _, reason := range []api.WakeReason{api.WakeReasonPromptInterrupted, api.WakeReasonUserStopped, api.WakeReasonRewound, api.WakeReasonTurnSettled, api.WakeReasonSessionClosed} {
		t.Run(string(reason), func(t *testing.T) {
			engine := NewLoopEngine()
			session := engine.Outcomes.For("s")
			q := engine.Nudges.sessionPendingQueue("s")
			wake := pendingLoopWake{wake: anchor.LegFinished, seq: 1, ticket: session.Receive(t.Context(), "s", 1, string(anchor.LegFinished))}
			q.push(wake)
			q.push(wake)
			claim, ok := q.pop()
			if !ok {
				t.Fatal("missing claim")
			}
			if _, duplicate := q.pop(); duplicate {
				t.Fatal("duplicated retry")
			}
			engine.Nudges.ClearPending("s", reason)
			engine.Nudges.enqueuePending("s", claim)
			result, err := wake.ticket.Await(t.Context())
			if err != nil || result.State != api.WakeStateDropped || result.Reason != reason {
				t.Fatalf("stale claim: %+v, %v", result, err)
			}
			if _, exists := engine.Nudges.Pending("s"); exists {
				t.Fatal("retired claim entered new queue")
			}
		})
	}
}

func TestClearSettlesDeferredWorkerTicket(t *testing.T) {
	engine := NewLoopEngine()
	s := engine.Outcomes.For("s")
	ticket := s.Receive(t.Context(), "s", 2, string(anchor.LegFinished))
	engine.Nudges.deferNudge(t.Context(), "s", pendingLoopWake{seq: 2, ticket: ticket, wake: anchor.LegFinished})
	engine.Nudges.ClearPending("s", api.WakeReasonUserStopped)
	r, err := ticket.Await(t.Context())
	if err != nil || r.Reason != api.WakeReasonUserStopped || len(r.Steps) != 3 || r.Steps[1].State != api.WakeStateDeferred {
		t.Fatalf("deferred wake: %+v, %v", r, err)
	}
}

func TestWorkerDeliveryIdentitySurvivesRelease(t *testing.T) {
	for _, path := range []string{"queued", "deferred", "held", "retry", "batch"} {
		t.Run(path, func(t *testing.T) {
			engine := NewLoopEngine()
			owner := engine.Outcomes.For("parent")
			queue := engine.Nudges.sessionPendingQueue("parent")
			entry := &activeBatchResume{leaseID: "lease"}
			if path == "batch" {
				engine.Deliveries.batchResumes.Store("parent", entry)
			}
			if path == "retry" {
				queue.retry.armed = true
			}
			submit := func(seq uint64, attempt int) pendingLoopWake {
				wake := pendingLoopWake{
					seq: seq, wake: anchor.WorkerTaskFinished, completingJobID: "job", env: anchor.Envelope{WorkerAttempt: attempt},
					ticket:   owner.Receive(t.Context(), "parent", seq, string(anchor.WorkerTaskFinished)),
					dedupKey: wakeDedupKey{owner: "parent", jobID: "job", attempt: attempt, outcome: string(anchor.WorkerTaskFinished)},
				}
				switch path {
				case "batch":
					if !engine.Deliveries.retainBatchCompletion("parent", wake) {
						t.Fatal("active lease refused batch completion")
					}
				case "retry":
					engine.Nudges.scheduleReadRetry(t.Context(), "parent", &wake, nil, nil)
				case "queued":
					queue.push(wake)
				case "deferred":
					queue.deferWorker(wake)
				case "held":
					queue.holdForRelease(wake, api.WakeReasonActiveHold)
				}
				return wake
			}
			first := submit(1, 1)
			if path == "queued" {
				queue.push(first)
			}
			duplicate := submit(2, 1)
			next := submit(3, 2)
			record, err := duplicate.ticket.Await(t.Context())
			if err != nil || record.State != api.WakeStateDropped || record.Reason != api.WakeReasonDuplicate {
				t.Fatalf("duplicate outcome %+v, %v", record, err)
			}
			var ready []pendingLoopWake
			switch path {
			case "batch":
				ready = engine.Deliveries.takeRecoveryBatchWakes("parent", entry)
			case "retry":
				ready, queue.retry.pending = queue.retry.pending, nil
			case "queued":
				for {
					item, ok := queue.pop()
					if !ok {
						break
					}
					ready = append(ready, item)
				}
			case "deferred":
				ready, _ = queue.release(&queue.deferred, nil)
			case "held":
				ready, _ = queue.release(&queue.held, func(item *pendingLoopWake) {
					item.ticket = owner.Receive(t.Context(), "parent", item.seq+3, string(item.wake))
				})
				for _, held := range []pendingLoopWake{first, next} {
					record, err := held.ticket.Await(t.Context())
					if err != nil || record.State != api.WakeStateHeld {
						t.Fatalf("release changed original held outcome %+v, %v", record, err)
					}
				}
			}
			if len(ready) != 2 || ready[0].seq != first.seq || ready[1].seq != next.seq {
				t.Fatalf("expected both attempts in order, got %+v", ready)
			}
			for _, item := range ready {
				item.ticket.Record(api.WakeStateDelivered, "", "turn", "")
				record, err := item.ticket.Await(t.Context())
				if err != nil || record.State != api.WakeStateDelivered {
					t.Fatalf("released attempt %+v, %v", record, err)
				}
			}
		})
	}
}
