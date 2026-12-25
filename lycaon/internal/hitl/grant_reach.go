package hitl

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// ForDevice returns the device grant of g's subject. Something of the machine is
// granted without a project; a site or an MCP tool keeps the project of its card.
func (g ApprovalGrant) ForDevice() ApprovalGrant {
	g.Scope, g.ChatSessionID = ApprovalGrantScopeDevice, ""
	if spec, _ := ApprovalGrantCategorySpecFor(g.Predicate.Category); spec.NamesMachine {
		g.ProjectID, g.ProjectDir = "", ""
	}
	return g
}

// Reach says where a grant holds, from the grant alone: a device grant that
// names a project holds there, and one without a project in every project.
func (g ApprovalGrant) Reach() api.ApprovalGrantReach {
	switch g.Scope {
	case ApprovalGrantScopeProject:
		return api.ApprovalGrantReachProject
	case ApprovalGrantScopeDevice:
		if strings.TrimSpace(g.ProjectID) == "" {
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

// CoverageWithReach returns the grant's coverage as a card states it. A device
// grant says in which projects it will hold, before the person answers.
func (g ApprovalGrant) CoverageWithReach() string {
	if g.Scope != ApprovalGrantScopeDevice {
		return g.Coverage
	}
	if g.Reach() == api.ApprovalGrantReachEveryProject {
		return g.Coverage + ", in every project"
	}
	return g.Coverage + ", in this project"
}
