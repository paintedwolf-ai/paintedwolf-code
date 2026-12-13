package turnguards

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/pkg/api"
)

const progressOpenBeforeCloseoutCode = "PROGRESS_OPEN_BEFORE_CLOSEOUT"

const synthesisDelayMaxPerPrompt = 2

// OpenProgress checks whether open progress rows block closeout on non-synthesis surfaces.
// It allows at most two normal corrective decisions per unchanged blocked state
// and settles with a typed incomplete/stopped refusal on exhaustion rather than
// waiving unfinished work into success.
func (m *Service) OpenProgress(ctx context.Context, sess *api.Session, history []api.Message, surfaceID string, workersIdle bool, implState surface.ImplementSessionState, invokeAllowed bool) (*guidance.Refusal, bool) {
	if m == nil || m.progress == nil || sess == nil || !invokeAllowed {
		return nil, false
	}
	decision, _, _ := m.evaluateFinishEligibility(ctx, sess, history, surfaceID, workersIdle, true, nil, invokeAllowed)
	if !decision.WorkersIdleForCloseout() {
		return nil, false
	}
	if decision.PendingProgressCount == 0 && implState.ProgressOpenCount > 0 {
		decision.PendingProgressCount = implState.ProgressOpenCount
	}
	return m.openProgressForDecision(ctx, sess, surfaceID, decision, invokeAllowed)
}

func (m *Service) openProgressForDecision(
	ctx context.Context,
	sess *api.Session,
	surfaceID string,
	decision workeroutcomes.ReportEligibilityDecision,
	invokeAllowed bool,
) (*guidance.Refusal, bool) {
	if m == nil || sess == nil || !invokeAllowed {
		return nil, false
	}
	surfaceID = strings.TrimSpace(surfaceID)
	if surfaceID == spawn.SurfaceImplementSynthesis || !guard.SurfaceFinishesWithUserProse(surfaceID) {
		return nil, false
	}
	pending := decision.PendingProgressCount
	if !decision.WorkersIdleForCloseout() || pending <= 0 {
		return nil, false
	}
	root := sessiontree.RootID(ctx, m.store, sess.ID)
	count, retry := m.closeouts.DelayForState(sess.ID, root, closeouts.ProgressDelay, decision.SubstantiveKey, true, synthesisDelayMaxPerPrompt)
	reject, block := m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Workers.WorkersIdle = true
		gc.Progress.ProgressOpenItems = int64(pending)
		gc.Workflow.SynthesisDelayCount = int64(count)
		data := map[string]any{"pending": pending}
		if len(decision.PendingRowIDs) > 0 {
			data["pending_rows"] = decision.PendingRowIDs
		}
		gc.PutRejectData(progressOpenBeforeCloseoutCode, data)
		return nil
	})
	if block && !retry {
		reject = reject.WithCause(guidance.ErrCloseoutStopped)
	}
	return reject, block
}
