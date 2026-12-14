package toolprofiles

import (
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// MissingRejectCodeError identifies a broken policy decision before it can
// be recorded or rendered as a denial.
type MissingRejectCodeError struct {
	Tool string
}

func (e *MissingRejectCodeError) Error() string {
	return "blocked tool policy decision has no rejection code: " + e.Tool
}

// PolicyBlockReject is the refusal a blocked decision hands the executor.
func PolicyBlockReject(decision *platform.PolicyDecision, tool, profileID string) (*toolrejection.ToolReject, error) {
	if decision == nil || decision.RejectCode.IsZero() {
		return nil, &MissingRejectCodeError{Tool: tool}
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
