package toolpolicy

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

type agentRosterKey struct{}

// WithAgentRoster attaches the agents of the turn, as its prompt states them. A
// nil roster attaches none.
func WithAgentRoster(ctx context.Context, roster *inject.AgentRoster) context.Context {
	if roster == nil {
		return ctx
	}
	return context.WithValue(ctx, agentRosterKey{}, roster)
}

// AgentRosterFromContext returns the turn's agents, or nil when none are attached.
func AgentRosterFromContext(ctx context.Context) *inject.AgentRoster {
	roster, _ := ctx.Value(agentRosterKey{}).(*inject.AgentRoster)
	return roster
}

// StartableAgents lists the agents the turn can start, for a refusal to name.
func StartableAgents(ctx context.Context) []string {
	roster := AgentRosterFromContext(ctx)
	if roster == nil {
		return nil
	}
	return append([]string{}, roster.Effective...)
}

// refuseUnavailable refuses a start of an agent that the turn's roster leaves
// out, with the reason that the roster gives.
func (e *engine) refuseUnavailable(ctx context.Context, sess *api.Session, operation string, row map[string]any) error {
	roster := AgentRosterFromContext(ctx)
	agent, _ := row["agent_type"].(string)
	if roster == nil || strings.TrimSpace(agent) == "" {
		return nil
	}
	excluded, ok := roster.Unavailable(agent)
	if !ok {
		return nil
	}
	return e.reject(ctx, sess, operation, row, &toolrejection.ToolReject{Code: excluded.Code, FailureClass: api.FailureClassPolicyRejection, Data: map[string]any{
		"agent_type":              excluded.Name,
		"workflow_allowed_agents": StartableAgents(ctx),
	}})
}
