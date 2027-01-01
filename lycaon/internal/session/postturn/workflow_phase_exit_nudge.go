package postturn

import (
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func (m *Service) WorkflowExit(
	ctx context.Context,
	sessionID, profileID string,
	turnTools []string,
) bool {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil) || m.coordinatorFrame == nil ||
		strings.TrimSpace(profileID) != orchestration.ProfileCoordinator ||
		turnDefersWorkflowPhaseExit(turnTools) {
		return false
	}
	sess, err := m.sessionStore.Get(ctx, strings.TrimSpace(sessionID))
	if err != nil || sess == nil {
		return false
	}
	frame, err := m.coordinatorFrame.BuildCoordinatorTurnFrame(ctx, sess.ID, sess)
	if err != nil {
		return false
	}
	wf := inject.WorkflowEvaluation(frame)
	if !wf.CoordinatorPhaseExitRequired() {
		return false
	}
	m.guidance.Emit(ctx, sess.ID, anchor.PhaseExitRequired, anchor.Envelope{Vars: map[string]any{
		"workflow_id": wf.WorkflowID,
		"phase_id":    wf.CurrentPhase,
	}})
	return true
}

func turnDefersWorkflowPhaseExit(turnTools []string) bool {
	return slices.ContainsFunc(turnTools, func(name string) bool {
		op, _ := recordrelations.OperationNamed(name)
		return op.Is(recordrelations.FactDefersPhaseExit) || toolcontract.IsClass(name, toolcontract.ClassDefersPhaseExit)
	})
}
