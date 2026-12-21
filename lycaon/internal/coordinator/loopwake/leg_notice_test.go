package loopwake_test

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubLegRunSource struct {
	run *api.WorkflowRun
}

func (s stubLegRunSource) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return s.run, nil
}
func (s stubLegRunSource) ActiveRunAndVars(context.Context, string) (*api.WorkflowRun, map[string]any, error) {
	return s.run, nil, nil
}
func (s stubLegRunSource) HasPendingApproval(context.Context, string) (bool, error) {
	return false, nil
}
func (s stubLegRunSource) HasOpenObligations(context.Context, string) (bool, error) {
	return false, nil
}

// I14: Two results of one workflow leg produce two distinct notices carrying
// their round, result_id, and leg_finished flag rather than collapsing into one.
func TestNudgeLegFinishedDistinctNoticesPerRoundAndResult(t *testing.T) {
	engine := loopwake.NewEngine()
	var envs []anchor.Envelope
	deps := loopwake.Deps{
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        stubLegRunSource{run: &api.WorkflowRun{ID: "run-1", Status: api.WorkflowRunStatusRunning, CurrentPhase: "implement"}},
			Approvals:   stubLegRunSource{},
			Obligations: stubLegRunSource{},
		},
		LoopWakeSignalDeps: loopwake.LoopWakeSignalDeps{
			HostTurnBlocked: func(context.Context, string) bool { return true },
		},
		QueueInform: func(_ context.Context, _ string, _ anchor.ID, env anchor.Envelope) {
			envs = append(envs, env)
		},
	}
	engine.SetDeps(deps)

	now := time.Now().UTC()
	engine.Nudges.NudgeLegFinished(context.Background(), "s1", now, "leg-1", 1, "res-1", false)
	engine.Nudges.NudgeLegFinished(context.Background(), "s1", now, "leg-1", 2, "res-2", true)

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
	if loopwake.HostWakeActionableFromHistory(history, state) {
		t.Fatal("continuing part pending overlay must not make host wake actionable")
	}

	// Once a completed or refused job has a pending overlay, it IS actionable.
	state.PendingOverlayIDs = []string{"job-part-1", "job-final"}
	if !loopwake.HostWakeActionableFromHistory(history, state) {
		t.Fatal("completed job pending overlay must make host wake actionable")
	}
}
