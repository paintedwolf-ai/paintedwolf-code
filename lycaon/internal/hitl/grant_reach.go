package hitl

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// Reach says where a grant holds. A device grant of a category bound to its
// project holds only there; one given without a project holds in every project.
func (g ApprovalGrant) Reach() api.ApprovalGrantReach {
	switch g.Scope {
	case ApprovalGrantScopeProject:
		return api.ApprovalGrantReachProject
	case ApprovalGrantScopeDevice:
		spec, _ := ApprovalGrantCategorySpecFor(g.Predicate.Category)
		if spec.DeviceHoldsEverywhere || strings.TrimSpace(g.ProjectID) == "" {
			return api.ApprovalGrantReachEveryProject
		}
		return api.ApprovalGrantReachProject
	case ApprovalGrantScopeOnce, ApprovalGrantScopeChat:
	}
	return api.ApprovalGrantReachChat
}

// HoldsIn reports whether a grant's reach includes work in one project. A chat
// grant holds in the chat's own project; the caller matches the chat.
func (g ApprovalGrant) HoldsIn(projectID string) bool {
	bound, here := strings.TrimSpace(g.ProjectID), strings.TrimSpace(projectID)
	switch g.Reach() {
	case api.ApprovalGrantReachEveryProject:
		return true
	case api.ApprovalGrantReachProject:
		return bound != "" && bound == here
	default:
		return bound == here
	}
}
