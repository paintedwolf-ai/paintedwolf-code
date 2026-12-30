package loopwake

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInterruptedWaitRetainedWhenSettleSaveFails(t *testing.T) {
	f := newParkFixture(t)
	call := f.park(t, "program-save-fail", "partial-result")
	_ = call

	// Close the underlying DB so SettleLease fails during interruption.
	if err := f.database.Close(); err != nil {
		t.Fatalf("close db: %v", err)
	}

	if accepted := f.loop.Subscriptions.interruptParkedProgram(t.Context(), parkSession, true); accepted {
		t.Fatal("interruptParkedProgram reported accepted despite SettleLease failure")
	}
	if _, stillParked := f.loop.Subscriptions.parkedPrograms.Load(parkSession); !stillParked {
		t.Fatal("parked program was removed from parkedPrograms even though saving the interrupted wait failed")
	}
}

func TestOutdatedPhaseWakeDoesNotStopParkedProgram(t *testing.T) {
	f := newParkFixture(t)
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
	}
	deps.HostWakeActionable = func(_ context.Context, in HostWakeActionableInput) api.WakeReason {
		if in.Wake == anchor.PhaseEntered {
			return api.WakeReasonNonActionable
		}
		return ""
	}
	f.loop.SetDeps(deps)

	call := f.park(t, "program-phase-stale", "interrupted-output")
	leaseID := call.parked.LeaseID()

	// Deliver an outdated phase-entered wake; it must be skipped without interrupting the parked program.
	f.loop.Nudges.deliverNudge(t.Context(), parkSession, pendingLoopWake{
		wake:   anchor.PhaseEntered,
		inform: anchor.PhaseEntered,
		env:    anchor.Envelope{},
	})

	select {
	case <-call.interrupted:
		t.Fatal("outdated phase event interrupted a running parked program")
	default:
	}
	if _, stillParked := f.loop.Subscriptions.parkedPrograms.Load(parkSession); !stillParked {
		t.Fatal("parked program was removed after outdated phase event")
	}
	status, _ := f.lease(t, leaseID)
	if status != "armed" {
		t.Fatalf("lease status = %q, want armed", status)
	}
}

func TestTransientSessionReadFailureRetriesWakeInsteadOfDropping(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		const id = "session-read-retry"
		engine := NewLoopEngine()
		deps := loopDepsForTest()

		var readAttempts atomic.Int32
		deps.GetSession = func(context.Context, string) (*api.Session, error) {
			if readAttempts.Add(1) == 1 {
				return nil, errors.New("transient sqlite busy")
			}
			return &api.Session{ID: id, Status: api.SessionStatusIdle}, nil
		}
		deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
			run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "work"},
		})
		deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) api.WakeReason { return "" }

		var prompts atomic.Int32
		deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
			prompts.Add(1)
			return &promptresult.Result{}, nil
		}
		engine.SetDeps(deps)

		engine.Nudges.deliverNudge(ctx, id, pendingLoopWake{
			wake:   anchor.PhaseEntered,
			inform: anchor.PhaseEntered,
		})
		if prompts.Load() != 0 {
			t.Fatalf("prompts immediately after failed session read = %d, want 0", prompts.Load())
		}

		// Advance fake clock past read retry backoff; the wake must retry and run the prompt.
		time.Sleep(defaultReadRetryBaseDelay * 2)
		synctest.Wait()

		if prompts.Load() != 1 {
			t.Fatalf("prompts after transient session read retry = %d, want 1 (attempts=%d)", prompts.Load(), readAttempts.Load())
		}
	})
}
