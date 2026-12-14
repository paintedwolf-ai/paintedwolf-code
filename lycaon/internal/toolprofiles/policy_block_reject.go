package toolprofiles

import (
	"fmt"

	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// InvalidPolicyDecisionError reports an absent policy decision or a blocked
// decision that omitted its typed policycode reason.
type InvalidPolicyDecisionError struct {
	Tool      string
	ProfileID string
}

func (e *InvalidPolicyDecisionError) Error() string {
	return fmt.Sprintf("invalid policy decision for tool %q and profile %q", e.Tool, e.ProfileID)
}

// PolicyBlockReject validates a blocked policy decision and returns the refusal
// it hands the executor. A nil decision or one without a typed RejectCode
// returns *InvalidPolicyDecisionError instead of synthesizing a policy code.
func PolicyBlockReject(decision *platform.PolicyDecision, tool, profileID string) (*toolrejection.ToolReject, error) {
	if decision == nil || decision.RejectCode.IsZero() {
		return nil, &InvalidPolicyDecisionError{Tool: tool, ProfileID: profileID}
	}
	data := decision.RejectData
	if data == nil {
		data = map[string]any{"tool": tool, "profile": profileID}
	}
	return &toolrejection.ToolReject{Code: decision.RejectCode, Data: data, FailureClass: api.FailureClassPolicyRejection}, nil
}

func policyBlockObservation(eval platform.PolicyContext) *toolrejection.ToolReject {
	data := map[string]any{
		"tool":    eval.ToolName,
		"profile": eval.ProfileID,
	}
	code := policycode.ToolProfileDenied
	if eval.ProfileID == toolcontract.CoordinatorProfileID {
		code = policycode.CoordinatorToolDenied
	}
	return &toolrejection.ToolReject{Code: code, Data: data}
}
