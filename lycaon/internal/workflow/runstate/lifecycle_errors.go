package runstate

import (
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/noticeerr"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

var (
	ErrAskWorkflowRequiresAgent = errors.New("switch to Agent mode to enter this workflow phase")
	// ErrActiveRunExists is returned when starting a run while one is already active.
	ErrActiveRunExists error = noticeerr.NewSentinel("active workflow run already exists", api.NoticeCodeWorkflowActive)
	// ErrOperationConflict reports an operation identity (HTTP operation_id, or a
	// tool call id acting as one) replayed against a receipt written for different
	// input. Every operation-identity surface wraps this so one HTTP mapping and
	// one tool rejection cover the whole family.
	ErrOperationConflict = errors.New("operation id was already used for different input")
	// ErrBlueprintApprovalConflict identifies bytes other than those reviewed.
	ErrBlueprintApprovalConflict = errors.New("blueprint approval content conflict")
	// ErrWorkflowReplacementTargetRequired requires a reviewed lineage target.
	ErrWorkflowReplacementTargetRequired = errors.New("workflow replacement target required")
	// ErrInvalidTransition is returned for illegal state transitions.
	ErrInvalidTransition = errors.New("invalid workflow transition")
	// ErrNoActiveRun is returned when no active workflow run exists for the session.
	ErrNoActiveRun = errors.New("no active workflow run")
	// ErrCoverageScansPending reports coverage facts asked for before the run's
	// bound scans settled; verdict admission and reports each answer it their way.
	ErrCoverageScansPending = errors.New("coverage scans have not settled")
	// ErrPlanNotDraft is returned when resuming a plan that is not in draft status.
	ErrPlanNotDraft = errors.New("plan is not draft")
	// ErrPlanNotFound is returned when a requested plan id does not exist.
	ErrPlanNotFound = errors.New("plan not found")
	// ErrBlueprintLaunchIncompatible is returned when the source path or target
	// workflow is not a valid blueprint launch pair.
	ErrBlueprintLaunchIncompatible = errors.New("blueprint launch target incompatible")
	// ErrBlueprintLaunchUnsupported is returned when the target lacks a blueprint: block.
	ErrBlueprintLaunchUnsupported = errors.New("blueprint launch target unsupported")
	// ErrFeedbackNotPending is returned when feedback resolve targets a non-pending phase.
	ErrFeedbackNotPending = errors.New("feedback not pending for phase")
	// ErrFeedbackEmptyResponse is returned when feedback resolve has an empty response.
	ErrFeedbackEmptyResponse = errors.New("feedback response required")
	// ErrDecisionNotPending is returned when a choice resolve targets a non-pending phase
	// (e.g. a stale or double-submitted card).
	ErrDecisionNotPending = errors.New("decision not pending for phase")
	// ErrNotChoicePhase is returned when a choice resolve targets a non-choice phase.
	ErrNotChoicePhase = errors.New("phase is not a choice phase")
	// ErrDecisionChoiceInvalid is returned when a choice is not among the phase options and the
	// phase does not allow an "Other" answer, or the selection count is wrong for the type.
	ErrDecisionChoiceInvalid = errors.New("choice not valid for phase")
	// ErrWorkflowStartRequiresHumanApproval is returned when a start lacks the approval of a person.
	ErrWorkflowStartRequiresHumanApproval = errors.New("workflow start requires human approval")
	// ErrHumanApprovalNotReady is returned when SyncHumanApproval / host Yes runs while
	// human_approval readiness is false (no force-ready override).
	ErrHumanApprovalNotReady = errors.New("human_approval not ready")
	// ErrPlanDraftRequired is returned when a plan workflow cannot link a draft at start.
	ErrPlanDraftRequired = errors.New("plan draft required at workflow start")
	// ErrInheritedBlueprintNotApproved is returned when an invoked workflow would
	// mutate against Blueprint bytes that the user did not approve.
	ErrInheritedBlueprintNotApproved = errors.New("inherited blueprint is not approved")
	// ErrTransitionUnknown is returned when FireTransition cannot resolve the edge.
	ErrTransitionUnknown = errors.New("unknown choice transition")
	// ErrTransitionActorDenied is returned when the caller is not listed on the edge.
	ErrTransitionActorDenied = errors.New("choice transition actor denied")
	// ErrTransitionNotArmed is returned when optional when: readiness is false.
	ErrTransitionNotArmed = errors.New("choice transition not armed")
	// ErrTransitionPendingInput is returned when a feedback or decision latch is open.
	ErrTransitionPendingInput = errors.New("choice transition blocked by pending user input")
)

// NotRunnableError indicates the run cannot accept prompts, tools, or dispatch.
type NotRunnableError struct {
	RunID  string
	Status api.WorkflowRunStatus
	Reason string
}

func (e *NotRunnableError) Error() string {
	if e.Reason != "" {
		return fmt.Sprintf("workflow not runnable: %s", e.Reason)
	}
	return "workflow not runnable"
}

// RefuseToolCall gives a tool call its refusal when err says that its workflow
// run takes no work, wherever that was found out. Another error stays itself.
func RefuseToolCall(tool string, err error) error {
	stopped, ok := IsNotRunnable(err)
	if !ok {
		return err
	}
	return &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{
		"tool": tool, "reason": "workflow_run_not_runnable",
		"workflow_run_id": stopped.RunID, "workflow_run_status": string(stopped.Status),
	}}
}

func IsNotRunnable(err error) (*NotRunnableError, bool) {
	var nr *NotRunnableError
	if errors.As(err, &nr) {
		return nr, true
	}
	return nil, false
}

// RunCannotContinue reports whether err is a settled fact about the run rather
// than a read that failed.
func RunCannotContinue(err error) bool {
	if _, ok := IsNotRunnable(err); ok {
		return true
	}
	return definitionLost(err)
}

// definitionLost reports a run that its workflow no longer describes: the
// version is gone, or it lacks the phase the run is in.
func definitionLost(err error) bool {
	var unavailable *WorkflowVersionUnavailableError
	var missing *workflowdef.PhaseMissingError
	return errors.As(err, &unavailable) || errors.As(err, &missing)
}

// NoticeCode reports the workflow-not-runnable notice.
func (e *NotRunnableError) NoticeCode() api.NoticeCode {
	return api.NoticeCodeWorkflowNotRunnable
}

// Unread marks a failed read of a workflow fact. That the workflow no longer
// describes the run is a known answer and stays as it is.
func Unread(fact string, err error) error {
	if err == nil || definitionLost(err) {
		return err
	}
	return &noticeerr.UnreadError{Fact: fact, Cause: err}
}

// HostHoldUnreadError reports a run that was read, without whether the host
// holds its phase. No turn may go by such a run; the chat can still show it.
type HostHoldUnreadError struct{ Cause error }

func (e *HostHoldUnreadError) Error() string { return e.Cause.Error() }
func (e *HostHoldUnreadError) Unwrap() error { return e.Cause }

// StoredDefinitionUnusable reports a run whose own stored definition can never
// be read again. A version missing from the catalog can still come back.
func StoredDefinitionUnusable(err error) bool {
	var unavailable *WorkflowVersionUnavailableError
	return errors.As(err, &unavailable) && unavailable.StoredDefinition != nil
}

// WorkflowVersionUnavailableError reports a run whose pinned workflow version
// cannot be had: the catalog holds it neither live nor sealed, or the
// definition stored with the run is unusable.
type WorkflowVersionUnavailableError struct {
	WorkflowID string
	Version    string
	// StoredDefinition is why the run's stored definition is unusable.
	StoredDefinition error
}

func (e *WorkflowVersionUnavailableError) Error() string {
	text := fmt.Sprintf("workflow %s@%s is unavailable and cannot be resumed", e.WorkflowID, e.Version)
	if e.StoredDefinition != nil {
		text += ": " + e.StoredDefinition.Error()
	}
	return text
}

func (e *WorkflowVersionUnavailableError) Unwrap() error { return workflowdef.ErrUnknownWorkflow }

func (e *WorkflowVersionUnavailableError) RejectionCode() policycode.Code {
	return policycode.WorkflowVersionUnavailable
}

func (e *WorkflowVersionUnavailableError) NoticeCode() api.NoticeCode {
	return api.NoticeCodeWorkflowVersionUnavailable
}
