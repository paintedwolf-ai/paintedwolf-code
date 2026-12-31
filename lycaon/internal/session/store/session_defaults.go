package store

import (
	"strings"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/pkg/api"
)

// ChildSessionPosture keeps implementation workers in build posture.
func ChildSessionPosture(parent api.SessionPosture, agentType string) api.SessionPosture {
	if strings.TrimSpace(agentType) == orchestration.ProfileImplementer {
		return api.SessionPostureBuild
	}
	if parent != "" {
		return parent
	}
	return api.SessionPostureBuild
}

// NewChild is the worker session a spawn of agentType under parent creates,
// before the store gives it an ID, a status and times. Creation and every
// projection of a worker that does not exist yet build it here. It has no model:
// a worker takes one from the agent pool when it is spawned, not from its parent.
func NewChild(parent *api.Session, agentType string) *api.Session {
	return &api.Session{
		ProjectID:       parent.ProjectID,
		OwnerPersonID:   parent.OwnerPersonID,
		ParentSessionID: parent.ID,
		RootSessionID:   parent.RootSessionID,
		AgentType:       strings.TrimSpace(agentType),
		Mode:            parent.Mode,
		Started:         parent.Started,
		Posture:         ChildSessionPosture(parent.Posture, agentType),
		WorkspacePath:   parent.WorkspacePath,
		WorkspaceRootID: parent.WorkspaceRootID,
	}
}

// defaultRootSessionAgentType returns agent_type for new sessions.
// Root coordinator shells default to coordinator; worker children set agent_type at spawn.
func defaultRootSessionAgentType(parentID string) string {
	if strings.TrimSpace(parentID) != "" {
		return ""
	}
	return orchestration.ProfileCoordinator
}

func normalizeSessionModelRef(providerID, model string) (string, string, error) {
	providerID = strings.TrimSpace(providerID)
	model = strings.TrimSpace(model)
	if (providerID == "") != (model == "") {
		return "", "", ErrSessionModelRefIncomplete
	}
	return providerID, model, nil
}
