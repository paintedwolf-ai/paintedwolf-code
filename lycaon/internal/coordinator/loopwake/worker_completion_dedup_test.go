package loopwake

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSameResultVsDistinctResultDeliveryBoundary(t *testing.T) {
	t.Run("run_scoped_atomic_kick_dedup", func(t *testing.T) {
		bf := newBatchResumeBarrierFixture(t)
		bf.loop.SetDeps(bf.deps)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-same",
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
			}()
		}
		close(start)
		wg.Wait()
		bf.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-distinct",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		bf.loop.Turns.WaitForAsyncTurns(t.Context())

		sameCount, distinctCount := 0, 0
		for _, s := range bf.workerFinishedSubjects() {
			switch s {
			case "job-same":
				sameCount++
			case "job-distinct":
				distinctCount++
			}
		}
		if sameCount != 1 || distinctCount != 1 {
			t.Fatalf("expected same=1 distinct=1, got same=%d distinct=%d", sameCount, distinctCount)
		}
	})

	t.Run("delivery_boundary_dedup_without_time_window", func(t *testing.T) {
		f := newQueuedWaitFixture(t)
		f.deps.WorkflowSource = nil
		f.deps.WorkerCycleIdle = func(context.Context, *api.Session, string) (bool, error) { return true, nil }
		kicks := &kick.KickEngine{}
		f.deps.QueueInform = func(_ context.Context, sessionID string, inform anchor.ID, env anchor.Envelope) {
			if inform == anchor.WorkerTaskFinished {
				kicks.QueueDeferred(sessionID, anchor.InformRender(inform), kick.WithSubject(env.Subject))
			}
		}
		f.loop.SetDeps(f.deps)

		var wg sync.WaitGroup
		start := make(chan struct{})
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				f.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-same-notimer",
					anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
			}()
		}
		close(start)
		wg.Wait()
		f.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), "session", "job-distinct-notimer",
			anchor.WorkerTaskFinished, anchor.WorkerTaskFinished, "", anchor.Envelope{})
		f.loop.Turns.WaitForAsyncTurns(t.Context())

		pending := kicks.PendingKickIDsUnless("session", nil)
		if len(pending) != 2 {
			t.Fatalf("expected kick.KickEngine to coalesce 4 same + 1 distinct into 2 kicks without time window, got %d (%v)",
				len(pending), pending)
		}
	})
}
