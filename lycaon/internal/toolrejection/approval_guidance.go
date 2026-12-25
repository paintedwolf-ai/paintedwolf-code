package toolrejection

import (
	"github.com/lycaon/lycaon/internal/policycode"
	"strings"
)

const UserGuidanceKey = "user_guidance"

// WithUserGuidance returns the refusal with what the user said when they
// declined.
func WithUserGuidance(reject *ToolReject, guidance string) *ToolReject {
	guidance = strings.TrimSpace(guidance)
	if reject == nil || guidance == "" {
		return reject
	}
	reject = reject.Clone()
	reject.Data[UserGuidanceKey] = guidance
	return reject
}

func ApprovalPlanInvalid() *ToolReject {
	return &ToolReject{Code: policycode.HostApprovalPlanInvalid}
}
