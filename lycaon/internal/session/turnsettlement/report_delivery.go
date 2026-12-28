package turnsettlement

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

type ReportEligibility interface {
	CheckReportEligibility(context.Context, *api.Session, []api.Message, string, []string) *promptresult.EligibilityDisposition
}

// A delivered blocker can end the turn while its verification row remains open.
func (m *Service) BindReportDelivery(sessions store.SessionRepository, checks ReportEligibility) {
	m.deliverReport = func(ctx context.Context, sess *api.Session, entry deferredTurnSettlement, rootID string) (bool, error) {
		admitted := entry.eligibility
		guard := store.PromotionVersionGuard{
			WorkerGeneration: admitted.WorkerGeneration,
			ProgressVersion:  admitted.ProgressVersion,
			ProgressRootID:   rootID,
		}
		return store.CommitReportIdle(ctx, sessions, sess.ID, admitted.RunID, guard, func(history []api.Message, phase string) (bool, error) {
			for i := len(history) - 1; i >= 0; i-- {
				msg := history[i]
				if msg.Role != api.MessageRoleAssistant || api.IsAgentNoteMessage(msg) {
					continue
				}
				report, ok := committedReportForPhase(msg, entry.closeoutID, admitted.RunID, phase)
				if !ok {
					return false, nil
				}
				checkCtx := ctx
				if admitted.Reach.Known() && !toolreach.FromContext(checkCtx).Known() {
					checkCtx = toolreach.WithRequest(checkCtx, admitted.Reach)
				}
				current := checks.CheckReportEligibility(checkCtx, sess, history, report.SurfaceID, admitted.TurnTools)
				if current == nil || current.Status == promptresult.EligibilityStatusUnknown {
					return false, errors.New("report eligibility unavailable")
				}
				if m.workflows != nil {
					if err := m.workflows.Policy.AssertSessionCompletion(ctx, sess.ID); err != nil {
						var incomplete *workflowfacts.IncompleteCloseoutError
						if errors.As(err, &incomplete) {
							if !(current.AllowsBlockedReport() && onlyBlockedSourceVerifyLeaf(incomplete.State.OpenLeaves)) {
								return false, nil
							}
						} else {
							return false, err
						}
					}
				}
				return current.AllowsBlockedReport() && !admitted.StaleAgainst(current), nil
			}
			return false, nil
		})
	}
}

func committedReportForPhase(msg api.Message, closeoutID, runID, phase string) (*api.CompletionReportMeta, bool) {
	if msg.ID != closeoutID || msg.Kind != api.MessageKindCompletionReport ||
		msg.DraftStatus != api.DraftStatusCommitted || msg.WorkflowRunID != runID {
		return nil, false
	}
	report := msg.CompletionReport
	if report == nil || len(report.Defects) != 0 || report.Phase != phase {
		return nil, false
	}
	return report, true
}

func (m *Service) settleReport(ctx context.Context, sess *api.Session, entry *deferredTurnSettlement, facts loopwake.TurnSettlementFacts) loopwake.UserTurnContinuation {
	loop := m.runtime.CoordinatorLoop()
	if m.deliverReport != nil {
		delivered, err := m.deliverReport(ctx, sess, *entry, facts.ProgressSessionID)
		if delivered {
			loop.Nudges.ResetSettlement(sess.ID)
			m.publishIdle(ctx, sess.ID, api.SessionIdleDispositionCompleted, nil)
			return loopwake.UserTurnReportDelivered
		}
		if err != nil {
			return loop.Nudges.RetrySettlementCheck(ctx, sess.ID, err)
		}
	}
	// A wake can defer the fresh decision. Retire the stale report before requeueing.
	entry.closeoutID, entry.eligibility = "", nil
	fresh := m.buildTurnSettlementFacts(ctx, ctx, sess.ID, entry.hostTurn, entry.closeoutID, entry.eligibility)
	fresh.TurnID = entry.turnID
	return loop.Waits.OnTurnComplete(ctx, sess.ID, fresh)
}

func onlyBlockedSourceVerifyLeaf(leaves []string) bool {
	if len(leaves) == 0 {
		return false
	}
	for _, leaf := range leaves {
		if leaf != "evidence_passed:verify" {
			return false
		}
	}
	return true
}
