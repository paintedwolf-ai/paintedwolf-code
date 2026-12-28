package phases

import (
	"context"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
	"log/slog"
)

type PhaseObligations interface {
	TriggerOnEnter(context.Context, *api.WorkflowRun, int64, string, workflowdef.PhaseDef) error
	EnsureOnEnter(context.Context, *api.WorkflowRun, int64, string, workflowdef.PhaseDef) error
}
type PhaseExplanations interface {
	Append(context.Context, *api.WorkflowRun, workflowdef.PhaseDef)
}
type PhaseReviews interface {
	StampEvidence(context.Context, *api.WorkflowRun, int64) error
}
type Entries struct {
	Blueprints   PhasePlans
	Obligations  PhaseObligations
	Explanations PhaseExplanations
	Reviews      PhaseReviews
}

func (m *Entries) Trigger(ctx context.Context, run *api.WorkflowRun, entryID int64, projectDir string, def workflowdef.PhaseDef) error {
	if m == nil {
		return nil
	}
	if def.HumanApproval != nil && runstate.RunHasBlueprint(run) {
		if err := m.Blueprints.SyncTranscriptForRun(ctx, run, false); err != nil {
			slog.WarnContext(ctx, "sync blueprint approval transcript", "run_id", run.ID, "phase", def.ID, "error", err)
		}
	}
	var triggerErr error
	if m.Obligations != nil {
		triggerErr = m.Obligations.TriggerOnEnter(ctx, run, entryID, projectDir, def)
	}
	m.Explanations.Append(ctx, run, def)
	if def.ReviewLoop != nil {
		if err := m.Reviews.StampEvidence(ctx, run, entryID); err != nil {
			slog.WarnContext(ctx, "stamp review loop evidence", "run_id", run.ID, "error", err)
		}
	}
	return triggerErr
}
