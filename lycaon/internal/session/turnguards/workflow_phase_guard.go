package turnguards

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

// BeforeReportPhase blocks completion outside the report phase.
func (m *Service) BeforeReportPhase(
	ctx context.Context,
	sess *api.Session,
	draft guidance.CloseoutDraft,
	surfaceID string,
	invokeAllowed bool,
) (*guidance.Refusal, bool) {
	if m == nil || sess == nil || m.workflows == nil || !invokeAllowed {
		return nil, false
	}
	if !guard.SurfaceFinishesWithUserProse(strings.TrimSpace(surfaceID)) {
		return nil, false
	}
	if !draft.HasAnswer() || draft.Verification.Valid() && draft.Verification.Method == verification.Blocked {
		return nil, false
	}
	state, err := m.workflows.Policy.ReportPhase(ctx, sess.ID)
	if err != nil {
		return refuseUnread(err)
	}
	if !state.Ahead {
		return nil, false
	}
	return m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Session.Phase = state.Phase
		gc.Progress.CloseoutHasAnswer = true
		gc.Workflow.WorkflowReportPhasePending = true
		gc.PutRejectData(policycode.WorkflowReportPhaseRequiredBeforeCloseout.String(), map[string]any{"phase": state.Phase})
		return nil
	})
}
