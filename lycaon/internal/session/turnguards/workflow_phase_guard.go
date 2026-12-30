package turnguards

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/pkg/api"
)

// BeforeReportPhase blocks completion outside the report phase unless host
// eligibility already established a structured blocked report.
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
	decision, _, _, _ := m.evaluateFinishEligibility(ctx, sess, nil, surfaceID, nil)
	return m.beforeReportPhase(ctx, sess, draft, decision.Status == promptresult.EligibilityStatusBlockedReport, surfaceID, invokeAllowed)
}

func (m *Service) beforeReportPhase(
	ctx context.Context,
	sess *api.Session,
	draft guidance.CloseoutDraft,
	allowsBlockedReport bool,
	surfaceID string,
	invokeAllowed bool,
) (*guidance.Refusal, bool) {
	if m == nil || sess == nil || m.workflows == nil || !invokeAllowed {
		return nil, false
	}
	if !guard.SurfaceFinishesWithUserProse(strings.TrimSpace(surfaceID)) {
		return nil, false
	}
	if !draft.HasAnswer() || allowsBlockedReport {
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
