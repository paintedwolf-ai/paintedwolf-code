package loopwake

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOutdatedPhaseWakeDoesNotStopParkedProgram(t *testing.T) {
	f := newParkFixture(t)
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: parkSession, Status: api.SessionStatusIdle}, nil
	}
	deps.HostWakeActionable = func(_ context.Context, in HostWakeActionableInput) (api.WakeReason, error) {
		if in.Wake == anchor.PhaseAdvanced {
			return api.WakeReasonNonActionable, nil
		}
		return "", nil
	}
	f.loop.SetDeps(deps)

	call := f.park(t, "program-phase-stale", "interrupted-output")
	leaseID := call.parked.LeaseID()

	// Deliver an outdated phase-advanced wake; it must be skipped without interrupting the parked program.
	f.loop.Nudges.deliverNudge(t.Context(), parkSession, pendingLoopWake{
		wake:   anchor.PhaseAdvanced,
		inform: anchor.PhaseAdvanced,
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
	deps.HostWakeActionable = func(context.Context, HostWakeActionableInput) (api.WakeReason, error) { return "", nil }

	var prompts atomic.Int32
	deps.RunPrompt = func(context.Context, HostWakeActionableInput) (*promptresult.Result, error) {
		prompts.Add(1)
		return &promptresult.Result{}, nil
	}
	engine.SetDeps(deps)

	engine.Nudges.deliverNudge(ctx, id, pendingLoopWake{
		wake:   anchor.PhaseAdvanced,
		inform: anchor.PhaseAdvanced,
	})
	if prompts.Load() != 0 {
		t.Fatalf("prompts immediately after failed session read = %d, want 0", prompts.Load())
	}

	engine.Subscriptions.AskAgain(ctx)
	engine.Turns.WaitForAsyncTurns(ctx)
	engine.Subscriptions.AskAgain(ctx)
	engine.Turns.WaitForAsyncTurns(ctx)

	if prompts.Load() != 1 {
		t.Fatalf("prompts after transient session read retry = %d, want 1 (attempts=%d)", prompts.Load(), readAttempts.Load())
	}
}
