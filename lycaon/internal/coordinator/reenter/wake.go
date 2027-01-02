package reenter

import (
	"context"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
)

// CoordinatorNudger schedules coordinator loop wakes after manifest same-phase re-enter.
type CoordinatorNudger interface {
	Nudge(ctx context.Context, sessionID string, wake, inform anchor.ID, legID string, env anchor.Envelope) *actionoutcome.Ticket
}

// NudgeOnManifestReenter wakes the coordinator for a same-phase re-enter that
// declares reenter_leg. The turn shows the finished leg from its owed row. A
// phase that injects worker-task-finished is woken by that row alone.
func NudgeOnManifestReenter(
	ctx context.Context,
	n CoordinatorNudger,
	sessionID string,
	manifest workflowdef.Manifest,
	previousPhase, newPhase string,
) {
	if n == nil {
		return
	}
	legID, ok := workflowphases.ReenterLegForAdvance(manifest, previousPhase, newPhase, sessionID)
	if !ok {
		return
	}
	def, hasDef := manifest.PhaseByID(newPhase)
	if hasDef && anchor.SameInform(def.OnReenter.InjectKick, anchor.WorkerTaskFinished) {
		return
	}
	_ = n.Nudge(ctx, sessionID, anchor.LegFinished, "", legID, anchor.Envelope{})
}
