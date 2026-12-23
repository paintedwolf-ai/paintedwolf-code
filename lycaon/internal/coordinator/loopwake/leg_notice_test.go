package loopwake

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
)

// I14: Two results of one workflow leg produce two distinct notices carrying
// their round, result_id, and leg_finished flag rather than collapsing into one.
func TestNudgeLegFinishedDistinctNoticesPerRoundAndResult(t *testing.T) {
	engine := NewLoopEngine()
	var envs []anchor.Envelope
	deps := loopDepsForTest()
	deps.GetSession = func(context.Context, string) (*api.Session, error) {
		return &api.Session{ID: "s1", Status: api.SessionStatusIdle}, nil
	}
	deps.WorkflowSource = workflowFixturePorts(StubLoopWF{
		run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "implement"},
	})
	deps.HostTurnBlocked = func(context.Context, string) bool { return true }
	deps.QueueInform = func(_ context.Context, _ string, _ anchor.ID, env anchor.Envelope) {
		envs = append(envs, env)
	}
	engine.SetDeps(deps)

	now := time.Now().UTC()
	engine.Nudges.NudgeLegFinished(context.Background(), "s1", anchor.LegFinishedFacts{LegID: "leg-1", CompletedAt: now, Round: 1, ResultHandle: "res-1"})
	engine.Nudges.NudgeLegFinished(context.Background(), "s1", anchor.LegFinishedFacts{LegID: "leg-1", CompletedAt: now, Round: 2, ResultHandle: "res-2", Finished: true})

	if len(envs) != 2 {
		t.Fatalf("queued leg notices = %d, want 2 (must not collapse two results of one leg)", len(envs))
	}
	if envs[0].Vars["round"] != 1 || envs[0].Vars["result_id"] != "res-1" || envs[0].Vars["leg_finished"] != false {
		t.Fatalf("first notice vars = %#v", envs[0].Vars)
	}
	if envs[1].Vars["round"] != 2 || envs[1].Vars["result_id"] != "res-2" || envs[1].Vars["leg_finished"] != true {
		t.Fatalf("second notice vars = %#v", envs[1].Vars)
	}
	if envs[0].Subject == envs[1].Subject {
		t.Fatalf("subjects collided: %q == %q", envs[0].Subject, envs[1].Subject)
	}
}

// I29 (PR 1): A continuing part's pending overlay must not make an activity
// timer or non-worker wake actionable while the worker's next round is in flight.
func TestHostWakeActionableIgnoresContinuingPartPendingOverlay(t *testing.T) {
	history := []api.Message{
		{Role: api.MessageRoleUser, Content: "implement feature"},
		{
			Role: api.MessageRoleAssistant,
			WorkerSummary: &api.WorkerSummaryMeta{
				WorkerID:       "job-part-1",
				WorkerRecordID: "w-1",
				Round:          1,
				NextRound:      2,
				Status:         api.WorkerSummaryStatusPartial,
			},
		},
	}
	state := surface.ImplementSessionState{
		WorkersInFlight:   1,
		PendingOverlayIDs: []string{"job-part-1"},
	}
	if HostWakeActionableFromHistory(history, state) {
		t.Fatal("continuing part pending overlay must not make host wake actionable")
	}

	// Once a completed or refused job has a pending overlay, it IS actionable.
	state.PendingOverlayIDs = []string{"job-part-1", "job-final"}
	state.HasWakeablePendingOverlay = true
	if !HostWakeActionableFromHistory(history, state) {
		t.Fatal("completed job pending overlay must make host wake actionable")
	}
}
