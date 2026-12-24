package profiles

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkflowToolAccessView resolves a workflow's explicit tool policy for one agent.
type WorkflowToolAccessView interface {
	AgentToolAccess(ctx context.Context, sessionID, agentType string) (sandbox.ToolAccess, error)
}

// SetWorkflowToolAccessView wires workflow-declared open-world tool access.
func (m *Service) SetWorkflowToolAccessView(v WorkflowToolAccessView) {
	if m != nil {
		m.workflowToolAccess = v
	}
}

// ResolveToolAccess reports the workflow-declared tool breadth for a session.
func (m *Service) ResolveToolAccess(ctx context.Context, sess *api.Session) (sandbox.ToolAccess, error) {
	if m == nil || sess == nil || m.workflowToolAccess == nil {
		return sandbox.ToolAccessProfile, nil
	}
	sessionID := strings.TrimSpace(sess.ID)
	if parentID := strings.TrimSpace(sess.ParentSessionID); parentID != "" {
		sessionID = parentID
	}
	agentType := strings.TrimSpace(sess.AgentType)
	if agentType == "" {
		agentType = orchestration.ProfileCoordinator
	}
	return m.workflowToolAccess.AgentToolAccess(ctx, sessionID, agentType)
}
