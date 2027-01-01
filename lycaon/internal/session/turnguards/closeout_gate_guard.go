package turnguards

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/grounding"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
	sessionverification "github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/session/workflowfacts"
	"github.com/lycaon/lycaon/internal/workerplan"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const closeoutGateDelayMaxPerPrompt = 2

// PendingOverlays keeps execution completion separate from delivery to the primary tree.
func (m *Service) PendingOverlays(ctx context.Context, sess *api.Session, implState surface.ImplementSessionState, invokeAllowed bool) (*guidance.Refusal, bool) {
	if m == nil || sess == nil || sess.IsWorkerChild() {
		return nil, false
	}
	pending := m.openResults(ctx, implState.PendingOverlayIDs)
	if len(pending) == 0 {
		return nil, false
	}
	reject, blocked := m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Workers.PendingOverlayPromote = true
		gc.Rejection.RejectObservation = "closeout_pending_overlays"
		gc.PutRejectData(policycode.OverlayDispositionRequiredBeforeCloseout.String(), m.pendingResultData(ctx, pending[0]))
		return nil
	})
	if blocked && !invokeAllowed {
		reject = reject.WithCause(guidance.ErrCloseoutStopped)
	}
	return reject, blocked
}

// refuseUnread refuses a completion whose requirements could not be read. It
// stops the closeout, as another attempt by the model cannot repair the read.
func refuseUnread(err error) (*guidance.Refusal, bool) {
	return guidance.NewRefusal(policycode.Code{}, err.Error()).WithCause(errors.Join(guidance.ErrCloseoutStopped, err)), true
}

// OpenGates bounds repair attempts independently of completion admission.
func (m *Service) OpenGates(ctx context.Context, sess *api.Session, workersIdle, invokeAllowed bool) (*guidance.Refusal, bool) {
	return m.openGatesWithDisposition(ctx, sess, workersIdle, invokeAllowed, nil)
}

func (m *Service) openGatesWithDisposition(ctx context.Context, sess *api.Session, workersIdle, invokeAllowed bool, disp *promptresult.EligibilityDisposition) (*guidance.Refusal, bool) {
	if m == nil || sess == nil || sess.IsWorkerChild() || m.workflows == nil {
		return nil, false
	}
	state, err := m.workflows.Policy.ActiveCloseoutGateState(ctx, sess.ID)
	if err != nil {
		return refuseUnread(err)
	}
	if !state.Gated || len(state.OpenLeaves) == 0 || !workersIdle {
		return nil, false
	}
	if sessionverification.AllowsBlockedSourceVerifyLeaves(disp, state.OpenLeaves) {
		return nil, false
	}
	root := sessiontree.Root(sess)
	leaves := strings.Join(state.OpenLeaves, ", ")
	count, retry := m.closeouts.Delay(sess.ID, root, closeouts.GateDelay, invokeAllowed, closeoutGateDelayMaxPerPrompt)
	reject, blocked := m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Workers.WorkersIdle = workersIdle
		gc.Session.Phase = state.Phase
		gc.Workflow.CloseoutGatesOpen = true
		gc.Workflow.CloseoutGateOpenLeaves = leaves
		gc.PutRejectData(policycode.WorkflowGatesOpenBeforeCloseout.String(), map[string]any{"phase": state.Phase, "closeout_gate_open_leaves": leaves})
		return nil
	})
	if blocked && !retry {
		cause := guidance.ErrCloseoutStopped
		if !invokeAllowed && count == 0 {
			cause = errors.Join(cause, guidance.ErrCloseoutNeedsRepairTurn)
		}
		reject = reject.WithCause(cause)
	}
	return reject, blocked
}

// closeoutGapFacts names the fact each closeout gap sets for the refusal copy.
var closeoutGapFacts = map[workerplan.Gap]string{
	workerplan.GapUnstarted:       "closeout_unstarted",
	workerplan.GapRoundActive:     "closeout_round_active",
	workerplan.GapRoundIncomplete: "closeout_round_incomplete",
	workerplan.GapCriteriaUnmet:   "closeout_criteria_unmet",
	workerplan.GapChangesPending:  "closeout_changes_pending",
	workerplan.GapChangesShelved:  "closeout_changes_shelved",
	workerplan.GapChangesRejected: "closeout_changes_rejected",
	workerplan.GapScanPending:     "closeout_scan_pending",
	workerplan.GapScanFailed:      "closeout_scan_failed",
}

// PlanCloseout blocks batch closeout while a planned worker is unsettled.
func (m *Service) PlanCloseout(ctx context.Context, sess *api.Session, workersIdle, invokeAllowed bool) (*guidance.Refusal, bool) {
	if m == nil || sess == nil || sess.IsWorkerChild() || m.planCloseout == nil || !workersIdle {
		return nil, false
	}
	workspacePath := ""
	if m.Workspace != nil {
		workspacePath, _ = m.Workspace.ActivePath(ctx, sess)
	}
	verdict, err := m.planCloseout.CheckSessionCloseout(ctx, sess.ID, workspacePath)
	if err != nil {
		return refuseUnread(err)
	}
	if verdict.OK {
		return nil, false
	}
	code := verdict.Code
	root := sessiontree.Root(sess)
	count, retry := m.closeouts.Delay(sess.ID, root, closeouts.GateDelay, invokeAllowed, closeoutGateDelayMaxPerPrompt)
	reject, blocked := m.ToolPolicy.FinishBlock(ctx, sess, func(gc *oar.GuardContext) error {
		gc.Workers.WorkersIdle = workersIdle
		grounding.ObserveVerdict(gc, grounding.GroundingVerdict{Code: code, LegID: verdict.LegID})
		data := map[string]any{
			"grounding_verdict":           code,
			"leg_id":                      verdict.LegID,
			"worker":                      verdict.Worker,
			closeoutGapFacts[verdict.Gap]: true,
		}
		if verdict.WorkID != "" {
			data["workflow_work_id"] = verdict.WorkID
		}
		if verdict.ResultID != "" {
			data["overlay_id"] = verdict.ResultID
		}
		if len(verdict.Unmet) > 0 {
			data["unmet_criteria"] = verdict.Unmet
		}
		if len(verdict.Outcomes) > 0 {
			data["criteria_outcomes"] = verdict.Outcomes
		}
		if verdict.ScanID != "" {
			data["scan_id"] = verdict.ScanID
		}
		gc.PutRejectData(code, data)
		return nil
	})
	if blocked && !retry {
		cause := guidance.ErrCloseoutStopped
		if !invokeAllowed && count == 0 {
			cause = errors.Join(cause, guidance.ErrCloseoutNeedsRepairTurn)
		}
		reject = reject.WithCause(cause)
	}
	return reject, blocked
}

// completionRefusal stops a completion no policy rule evaluated, so it carries
// its own words for the person.
func completionRefusal(code policycode.Code, decision workeroutcomes.ReportEligibilityDecision, cause error) error {
	return guidance.NewRefusal(code, cause.Error()).
		WithPolicyCopy(map[string]string{"message": "The answer was held back: " + openWork(decision) + "."}).
		WithCause(cause)
}

func openWork(decision workeroutcomes.ReportEligibilityDecision) string {
	switch decision.BlockReason {
	case workeroutcomes.EligibilityBlockOpenProgress:
		return "the checklist still has open steps"
	case workeroutcomes.EligibilityBlockPendingOverlays:
		return "changes from a worker still await a decision"
	case workeroutcomes.EligibilityBlockAskingDecisions:
		return "a worker is waiting for an answer"
	case workeroutcomes.EligibilityBlockActiveWorkers, workeroutcomes.EligibilityBlockPendingDeliveries:
		return "workers have not finished"
	case workeroutcomes.EligibilityBlockUnaccountedResults:
		return "results from workers have not been considered"
	case workeroutcomes.EligibilityBlockSourceVerification:
		return "a required check has not passed"
	case workeroutcomes.EligibilityBlockUnknownWorkerRead, workeroutcomes.EligibilityBlockUnknownProgressRead, workeroutcomes.EligibilityBlockUnknownCheckRead:
		return "the state of the work could not be read"
	default:
		return "work on this request is still open"
	}
}

// AssertCompletion also covers host-assembled and forced closeouts.
// It requires a positive known worker reading; unknown reads never bypass
// idle-only completion gates.
func (m *Service) AssertCompletion(ctx context.Context, sess *api.Session, mode promptresult.CompletionBarrierMode) error {
	if m == nil || sess == nil || sess.IsWorkerChild() {
		return nil
	}
	decision, implState, _, _ := m.evaluateFinishEligibility(ctx, sess, nil, "", nil)
	if decision.Status == promptresult.EligibilityStatusUnknown || implState.WorkersUnread != nil {
		cause := guidance.ErrCloseoutStopped
		if decision.Inputs.Unknown != nil {
			cause = errors.Join(cause, decision.Inputs.Unknown)
		}
		return completionRefusal(policycode.Code{}, decision, cause)
	}
	if decision.Status == promptresult.EligibilityStatusBlockedReport {
		if mode != promptresult.CompletionBarrierBlockedReport {
			return completionRefusal(policycode.ProgressOpenBeforeCloseout, decision, guidance.ErrCloseoutStopped)
		}
	} else if decision.Status == promptresult.EligibilityStatusBlocked && mode == promptresult.CompletionBarrierBlockedReport {
		remedyCode, _ := policycode.Resolve(decision.RemedyCode)
		return completionRefusal(remedyCode, decision, guidance.ErrCloseoutStopped)
	}
	if reject, blocked := m.PendingOverlays(ctx, sess, implState, false); blocked {
		return reject
	}
	idle := decision.WorkersIdleForCloseout()
	if reject, blocked := m.PlanCloseout(ctx, sess, idle, false); blocked {
		return reject
	}
	var blockedDisp *promptresult.EligibilityDisposition
	if mode == promptresult.CompletionBarrierBlockedReport {
		blockedDisp = decision.Disposition()
	}
	reject, blocked := m.openGatesWithDisposition(ctx, sess, idle, false, blockedDisp)
	if blocked {
		return reject
	}
	if !idle || m.workflows == nil {
		return nil
	}
	if err := m.workflows.Policy.AssertSessionCompletion(ctx, sess.ID); err != nil {
		var incomplete *workflowfacts.IncompleteCloseoutError
		if errors.As(err, &incomplete) && sessionverification.AllowsBlockedSourceVerifyLeaves(blockedDisp, incomplete.State.OpenLeaves) {
			return nil
		}
		return err
	}
	return nil
}

// openResults drops pending jobs whose result the coordinator shelved: keeping
// changes unlanded on purpose is a disposition. A failed lookup keeps the job.
func (m *Service) openResults(ctx context.Context, jobIDs []string) []string {
	if m.jobNames == nil {
		return jobIDs
	}
	out := make([]string, 0, len(jobIDs))
	for _, id := range jobIDs {
		names, ok, err := m.jobNames.NamesByJob(ctx, id)
		if err == nil && ok && names.Change == workerrecords.ChangeShelved {
			continue
		}
		out = append(out, id)
	}
	return out
}

// pendingResultData names a pending result by its worker and handle; the
// coordinator never addresses the job.
func (m *Service) pendingResultData(ctx context.Context, jobID string) map[string]any {
	data := map[string]any{}
	if m.jobNames == nil {
		return data
	}
	names, ok, err := m.jobNames.NamesByJob(ctx, jobID)
	if err != nil {
		slog.WarnContext(ctx, "name a pending result for closeout", "job_id", jobID, "error", err)
		return data
	}
	if ok {
		data["worker"] = names.Worker
		if names.Handle != "" {
			data["overlay_id"] = names.Handle
		}
	}
	return data
}
