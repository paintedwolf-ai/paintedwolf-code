package toolexecution

import (
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolapproval"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// toolapproval.ApprovalExplanation is reviewed host copy for a tool approval ask.

// ApprovalExplainer renders reviewed explanation copy for proposed actions.
type ApprovalExplainer interface {
	ExplainApproval(action hitl.ProposedAction) toolapproval.ApprovalExplanation
}

// StoppedJobsResolver returns the running jobs a stop command's words name by
// handle, or nil when any word could name another program once it runs.
type StoppedJobsResolver func(sessionID string, words []string) []commandprogram.StopTarget

// ApprovalOutcomeRenderer renders catalog copy for tool approvals that end without approval.
type ApprovalOutcomeRenderer interface {
	// ApprovalOutcome returns the rendered message, or the code when it is unknown.
	ApprovalOutcome(code string, ctx map[string]any) string
}

func (e *Approvals) approvalRefusal(code policycode.Code) *guidance.Refusal {
	class := api.FailureClassHostRejection
	if code == policycode.ApprovalDenied {
		class = api.FailureClassPolicyRejection
	}
	return guidance.NewRefusal(code, e.outcomeMessage(code.String(), nil)).WithCause(&toolrejection.ToolReject{Code: code, FailureClass: class, OwnerRef: "approval"})
}
