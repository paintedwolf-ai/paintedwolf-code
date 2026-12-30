package loopwake

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/workerstate"
)

func runningWorkerReading(projectID, sessID string, decision, prereq bool) workeroutcomes.ParentReading {
	r := workeroutcomes.ParentReading{
		ProjectID:            projectID,
		CoordinatorSessionID: sessID,
		Known:                true,
		Generation:           1,
		Workers: []workeroutcomes.WorkerReading{
			{
				Key: workeroutcomes.WorkerRoundKey{
					ProjectID:            projectID,
					CoordinatorSessionID: sessID,
					WorkerID:             "w1",
					WorkerName:           "w1",
					Ordinal:              1,
					JobID:                "job-running",
				},
				State: workerstate.Working,
			},
		},
	}
	if decision {
		r.Workers = append(r.Workers, workeroutcomes.WorkerReading{
			Key: workeroutcomes.WorkerRoundKey{
				ProjectID:            projectID,
				CoordinatorSessionID: sessID,
				WorkerID:             "w2",
				WorkerName:           "w2",
				Ordinal:              1,
				JobID:                "job-decision",
			},
			State: workerstate.Asking,
		})
	}
	if prereq {
		r.Workers = append(r.Workers, workeroutcomes.WorkerReading{
			Key: workeroutcomes.WorkerRoundKey{
				ProjectID:            projectID,
				CoordinatorSessionID: sessID,
				WorkerID:             "w3",
				WorkerName:           "w3",
				Ordinal:              1,
				JobID:                "job-prereq",
			},
			State: workerstate.Waiting,
			Prerequisite: workeroutcomes.PrerequisiteState{
				Held:              true,
				HasActiveProducer: false,
				ActionableFailure: true,
			},
		})
	}
	return r
}

func TestWakeAdmissionPredicate_DeferredOrdinaryWakeAdmittedOnInterrupts(t *testing.T) {
	cases := []struct {
		name     string
		decision bool
		prereq   bool
	}{
		{name: "decision_interrupt", decision: true},
		{name: "prerequisite_interrupt", prereq: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newWholeSetHarness(t, "sess-admit-"+tc.name)
			// Start with a running sibling and no interrupt so an ordinary wake defers.
			h.setReading(runningWorkerReading(h.projectID, h.sessionID, false, false), nil)

			_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
			h.loop.Turns.WaitForAsyncTurns(ctx)
			if got := h.promptCount.Load(); got != 0 {
				t.Fatalf("prompts while running sibling without interrupt = %d, want 0", got)
			}
			if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
				t.Fatal("expected ordinary wake to be deferred while sibling runs without interrupt")
			}

			// Open an actionable interrupt while the sibling is still running.
			h.setReading(runningWorkerReading(h.projectID, h.sessionID, tc.decision, tc.prereq), nil)
			if h.loop.Cycles.workerCycleIdle(ctx, h.sessionID, "") {
				t.Fatal("strict workerCycleIdle must remain false while sibling is still running")
			}

			h.mu.Lock()
			readsBefore := h.readCount
			h.mu.Unlock()

			h.loop.Nudges.DrainPending(ctx, h.sessionID)
			h.loop.Turns.WaitForAsyncTurns(ctx)

			if got := h.promptCount.Load(); got != 1 {
				t.Fatalf("prompts after %s = %d, want 1", tc.name, got)
			}
			h.mu.Lock()
			readsDelta := h.readCount - readsBefore
			h.mu.Unlock()
			if readsDelta > 20 {
				t.Fatalf("excessive read count during drain (%d), indicates spin loop", readsDelta)
			}
		})
	}
}

func TestWakeAdmissionPredicate_RunnableSiblingWithoutInterruptStaysDeferred(t *testing.T) {
	ctx := t.Context()
	h := newWholeSetHarness(t, "sess-admit-ctrl-run")
	h.setReading(runningWorkerReading(h.projectID, h.sessionID, false, false), nil)

	_ = h.loop.Nudges.Nudge(ctx, h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	h.loop.Turns.WaitForAsyncTurns(ctx)

	h.mu.Lock()
	readsBefore := h.readCount
	h.mu.Unlock()

	h.loop.Nudges.DrainPending(ctx, h.sessionID)
	h.loop.Turns.WaitForAsyncTurns(ctx)

	if got := h.promptCount.Load(); got != 0 {
		t.Fatalf("prompts while sibling running without interrupt = %d, want 0", got)
	}
	if !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatal("expected ordinary wake to remain deferred without interrupt")
	}
	h.mu.Lock()
	readsDelta := h.readCount - readsBefore
	h.mu.Unlock()
	if readsDelta > 10 {
		t.Fatalf("excessive read count (%d) while staying deferred", readsDelta)
	}
}
