package turnguards

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) BeforeTool(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,

	tool string,
	args map[string]any,
) (string, bool, error) {
	return m.beforeTool(ctx, sess, history, tool, args, nil)
}

// BeforeWait holds back a wait for something of the host that the running command
// of a call comes to, as BeforeTool holds back a command whose text shows it.
func (m *Service) BeforeWait(ctx context.Context, sessionID, callID string) error {
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	surfaceID := m.surface.PromptTurnSurfaceID(sessionID)
	if sess.IsWorkerChild() || !surface.PublishesMidTurnText(surfaceID) {
		return nil
	}
	history, err := m.messages(ctx, sessionID)
	if err != nil {
		return err
	}
	if !guard.HoldsReachedWait(ctx, history, callID) {
		return nil
	}
	reject, blocked, err := m.ToolPolicy.Block(ctx, oar.AnchorCoordinatorPreInvoke, sess, toolcontract.ToolCommand, nil, func(gc *oar.GuardContext) error {
		guard.ObserveReachedWait(ctx, history, gc)
		gc.Session.MidTurnEvidenceUnreadable = m.midTurnEvidenceUnreadable(ctx, sessionID, history)
		return nil
	})
	if blocked && reject != nil {
		return reject.WithCause(&toolrejection.ToolReject{Code: reject.Code()})
	}
	return err
}

// BeforeRow asks the rules of the posture, the workflow and the project about a
// row that the session is about to write.
func (m *Service) BeforeRow(ctx context.Context, sessionID string, op recordrelations.WriteOperation, row map[string]any) error {
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	return toolpolicy.NewOperationRules(m.PolicyDependencies()).EvaluateOperation(ctx, sess, op, row)
}

// BeforeWorkerRow judges a row that starts a worker. starting are the workers
// that the same commit starts before it.
func (m *Service) BeforeWorkerRow(ctx context.Context, sessionID string, args map[string]any, starting []api.WorkerTask) error {
	return m.beforeRow(ctx, sessionID, startWorkerRow, args, starting)
}

// BeforeInstructionRow judges a row that instructs a worker.
func (m *Service) BeforeInstructionRow(ctx context.Context, sessionID string, args map[string]any) error {
	return m.beforeRow(ctx, sessionID, instructWorkerRow, args, nil)
}

// The record operations that give a worker work.
const (
	startWorkerRow    = "workers.insert"
	instructWorkerRow = "instructions.insert"
)

func (m *Service) beforeRow(ctx context.Context, sessionID, operation string, args map[string]any, starting []api.WorkerTask) error {
	sess, err := m.store.Get(ctx, sessionID)
	if err != nil {
		return err
	}
	// Only a wait reads the history.
	_, blocked, err := m.beforeTool(ctx, sess, nil, operation, args, starting)
	if err == nil && blocked {
		err = errors.New(operation + " was stopped without a reason")
	}
	return err
}

func (m *Service) beforeTool(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,
	tool string,
	args map[string]any,
	starting []api.WorkerTask,
) (string, bool, error) {
	var identity workeradmission.TaskIdentity
	if tool == startWorkerRow && sess != nil {
		var err error
		identity, err = m.taskIdentities.Resolve(ctx, sess.ID, args)
		if err != nil {
			return "", false, err
		}
	}
	if reject, blocked, err := m.ToolPolicy.Block(ctx, oar.AnchorSessionPreInvoke, sess, tool, args, func(gc *oar.GuardContext) error {
		m.observeAskWorkerWrites(ctx, sess, tool, args, identity, gc)
		return nil
	}); blocked || err != nil {
		if reject != nil {
			return "", false, reject
		}
		return "", blocked, err
	}
	implState := m.state.ForSession(ctx, sess)
	if tool == startWorkerRow && implState.WorkflowUnread != nil {
		return "", false, implState.WorkflowUnread
	}
	surfaceID := m.surface.PromptTurnSurfaceID(sess.ID)
	progressState := m.progressPrerequisitesOf(ctx, sess)
	if progressState.Unread != nil && !progressState.WorkerChild && progress.IsProgressGatedTool(tool) {
		return "", false, progressState.Unread
	}
	reviewLoopActive, waiting := progressState.ReviewLoopActive, progressState.Reconciliation
	if m.accountsForWaitingResult(ctx, sess, tool, args, waiting) {
		waiting = nil
	}
	guardDeps := m.WorkerAdmission()
	guardDeps.Starting = starting
	if reject, skip, err := m.ToolPolicy.Block(ctx, oar.AnchorCoordinatorPreInvoke, sess, tool, args, func(gc *oar.GuardContext) error {
		guard.ObserveWaitVisibility(ctx, sess, history, tool, args, surface.PublishesMidTurnText(surfaceID), gc)
		if gc.Session.UnpublishedToolTextPending {
			gc.Session.MidTurnEvidenceUnreadable = m.midTurnEvidenceUnreadable(ctx, sess.ID, history)
		}
		guard.ObserveTaskWhilePendingUserInput(sess, implState, tool, gc)
		guard.ObserveCoordinatorWorkerBranchPath(sess, tool, args, gc)
		guard.ObserveProgressMissingBeforeDispatch(sess, progressState.Missing, tool, reviewLoopActive, gc)
		guard.ObserveProgressReconciliationBeforeDispatch(sess, progressState.OpenSteps, tool, waiting, gc)
		guard.ObserveCoordinatorBatchPhaseTool(sess, tool, implState, m.Batch.TurnGuard(sess.ID), gc)
		guard.ObserveCoordinatorSynthesisWrapupTool(surfaceID, tool, offered(ctx, tool), gc)
		return workeradmission.ObserveTaskDispatch(ctx, guardDeps, sess, identity, gc)
	}); skip || err != nil {
		if reject != nil {
			return "", false, reject
		}
		return "", skip, err
	}
	return "", false, nil
}

// offered reports whether the turn offers a tool, or for a row the command that
// writes it. What a row may do is its grant.
func offered(ctx context.Context, tool string) bool {
	if tool == startWorkerRow || tool == instructWorkerRow {
		tool = toolcontract.ToolCommand
	}
	return tools.ToolOffered(ctx, tool)
}

func (m *Service) BeforeFinish(
	ctx context.Context,
	sess *api.Session,
	history []api.Message,

	lastAssistant string,
	draft guidance.CloseoutDraft,
	surfaceID string,
	workersIdle bool,
	turnTools []string,
	invokeAllowed bool,
) (reject *guidance.Refusal, blocked bool) {
	if m == nil || sess == nil {
		return nil, false
	}
	if sess.IsWorkerChild() {
		pending, err := m.decisions.DecisionPending(ctx, sess.ID)
		if err != nil {
			return refuseUnread(err)
		}
		if pending {
			return nil, false
		}
	}
	defer func() {
		if !blocked {
			reject, blocked = m.AfterTurn(ctx, sess, lastAssistant, workersIdle)
		}
	}()
	if sess.IsWorkerChild() {
		return m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
			if invokeAllowed {
				delivered := false
				if job := workercontext.Job(ctx); job != "" {
					var err error
					if _, delivered, err = m.deliveries.Get(ctx, job); err != nil {
						return err
					}
				}
				if !delivered {
					gc.Rejection.RejectObservation = "worker_report_required"
				}
			}
			return nil
		})
	}
	decision, implState, sourceEval, sourceEvalErr := m.evaluateFinishEligibility(ctx, sess, history, surfaceID, turnTools)
	if decision.Status == promptresult.EligibilityStatusSideReply || decision.Status == promptresult.EligibilityStatusExempt {
		return nil, false
	}
	// An unknown/failed worker reading can never certify settlement, even on
	// forced closeout (invokeAllowed == false).
	if decision.Status == promptresult.EligibilityStatusUnknown && !invokeAllowed {
		cause := guidance.ErrCloseoutStopped
		if decision.Inputs.Unknown != nil {
			cause = errors.Join(cause, decision.Inputs.Unknown)
		}
		return guidance.NewRefusal(policycode.CoordinatorHostTurnRequiresWait, cause.Error()).WithCause(cause), true
	}
	implState.ProgressOpenCount = decision.PendingProgressCount
	if decision.HasUnresolvedOverlays && len(implState.PendingOverlayIDs) == 0 {
		implState.PendingOverlayIDs = append([]string(nil), decision.Inputs.Obligations.PendingOverlayJobIDs...)
	}
	if reject, block := m.PendingOverlays(ctx, sess, implState, invokeAllowed); block {
		return reject, true
	}
	effectiveWorkersIdle := decision.WorkersIdleForCloseout()
	trimmedSurface := strings.TrimSpace(surfaceID)
	if invokeAllowed && decision.BlockReason == workeroutcomes.EligibilityBlockOpenProgress &&
		trimmedSurface != spawn.SurfaceImplementSynthesis && guard.SurfaceFinishesWithUserProse(trimmedSurface) {
		if decision.Status != promptresult.EligibilityStatusBlockedReport {
			if reject, block := m.openProgressForDecision(ctx, sess, surfaceID, decision, invokeAllowed); block {
				return reject, true
			}
		}
	}
	if invokeAllowed {
		var batchTurn guard.BatchTurnGuard
		if m.Batch != nil {
			batchTurn = m.Batch.TurnGuard(sess.ID)
		}
		if reject, block := m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
			guard.ObserveCoordinatorHostNoToolTurn(
				sess, history, lastAssistant, draft, turnTools, surfaceID, effectiveWorkersIdle, implState, batchTurn, gc,
			)
			if !decision.Eligible && decision.BlockReason != workeroutcomes.EligibilityBlockOpenProgress {
				gc.Session.IsHostCycleTurn = true
			}
			if !decision.Eligible {
				gc.PutRejectData(policycode.CoordinatorHostTurnRequiresWait.String(), decision.RefusalFacts())
			}
			return nil
		}); block {
			if reject != nil && reject.Code() == policycode.CoordinatorHostTurnRequiresWait && m.closeouts != nil {
				root := sessiontree.Root(sess)
				if _, retry := m.closeouts.DelayForState(sess.ID, root, closeouts.ProgressDelay, decision.SubstantiveKey, true, synthesisDelayMaxPerPrompt); !retry {
					reject = reject.WithCause(guidance.ErrCloseoutStopped)
				}
			}
			return reject, true
		}
	}
	if reject, block := m.MissingVerdict(ctx, sess, effectiveWorkersIdle, invokeAllowed); block {
		return reject, true
	}
	allowsBlocked := decision.Status == promptresult.EligibilityStatusBlockedReport
	if reject, block := m.beforeReportPhase(ctx, sess, draft, allowsBlocked, surfaceID, invokeAllowed); block {
		return reject, true
	}
	if reject, block := m.sourceEvidenceWithEval(ctx, sess, sourceEval, sourceEvalErr, surfaceID, invokeAllowed); block {
		return reject, true
	}
	if reject, block := m.PlanCloseout(ctx, sess, effectiveWorkersIdle, invokeAllowed); block {
		return reject, true
	}
	if reject, block := m.openGatesWithDisposition(ctx, sess, effectiveWorkersIdle, invokeAllowed, decision.Disposition()); block {
		return reject, true
	}
	return nil, false
}

// midTurnEvidenceUnreadable repeats publication's read, so wait feedback can tell a
// host failure from a citation defect. A host with no ledger wired has no such failure.
func (m *Service) midTurnEvidenceUnreadable(ctx context.Context, sessionID string, history []api.Message) bool {
	if m.Verification == nil || m.Verification.Evidence == nil {
		return false
	}
	_, err := guidance.MidTurnEvidence(ctx, m.Verification.Evidence, sessionID, history)
	return err != nil
}
