package turnguards

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/pkg/api"
)

const synthesisDelayMaxPerPrompt = 2

// openProgressForDecision holds a closeout back while plan rows are open on a
// surface that finishes with user prose. It allows at most two normal
// corrective decisions per unchanged blocked state, then settles as stopped
// rather than waiving unfinished work into success.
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
	_, retry := m.closeouts.DelayForState(sess.ID, root, closeouts.ProgressDelay, decision.SubstantiveKey, true, synthesisDelayMaxPerPrompt)
	reject, block := m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Workers.WorkersIdle = true
		gc.Progress.ProgressOpenItems = int64(pending)
		data := map[string]any{"pending": pending}
		if len(decision.PendingRowIDs) > 0 {
			data["pending_rows"] = decision.PendingRowIDs
		}
		gc.PutRejectData(policycode.ProgressOpenBeforeCloseout.String(), data)
		return nil
	})
	if block && !retry {
		reject = reject.WithCause(guidance.ErrCloseoutStopped)
	}
	return reject, block
}
