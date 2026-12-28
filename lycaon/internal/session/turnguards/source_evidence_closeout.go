package turnguards

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/pkg/api"
)

// SourceEvidence enforces explicit workflow checks using the host source-gate
// evaluation. A current settled failure/unverifiable check or unavailable
// execution tools permits reporting the blocker without passing the gate.
func (m *Service) SourceEvidence(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	surfaceID string,
	invokeAllowed bool,
) (*guidance.Refusal, bool) {
	if m == nil || m.Verification == nil || sess == nil || !invokeAllowed || sess.IsWorkerChild() {
		return nil, false
	}
	eval, err := m.Verification.EvaluateSourceGate(ctx, sess, history)
	return m.sourceEvidenceWithEval(ctx, sess, eval, err, surfaceID, invokeAllowed)
}

func (m *Service) sourceEvidenceWithEval(
	ctx context.Context,
	sess *api.Session,
	eval sessionverification.SourceGateEvaluation,
	evalErr error,
	surfaceID string,
	invokeAllowed bool,
) (*guidance.Refusal, bool) {
	if m == nil || m.Verification == nil || sess == nil || !invokeAllowed || sess.IsWorkerChild() {
		return nil, false
	}
	surfaceID = strings.TrimSpace(surfaceID)
	if surfaceID == spawn.SurfaceImplementSynthesis || !guard.SurfaceFinishesWithUserProse(surfaceID) {
		return nil, false
	}
	if evalErr != nil {
		return refuseUnread(evalErr)
	}
	if !eval.Required || eval.Passed || eval.CurrentFailed || eval.ExecutionUnavailable {
		return nil, false
	}
	return m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Progress.VerifyRequired = true
		gc.Progress.VerifierPass = false
		revision, _ := m.Verification.Revision(ctx, m.Verification.SourceEvidenceRoot(ctx, sess))
		gc.PutRejectData(policycode.SourceEvidenceUnmetBeforeCloseout.String(), map[string]any{
			"source_revision": revision,
			"cap":             sessionverification.MaxAttemptsPerRun,
		})
		return nil
	})
}
