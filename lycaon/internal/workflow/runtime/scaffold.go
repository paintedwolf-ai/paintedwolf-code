package runtime

import (
	"context"

	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// ScaffoldVarsForSession returns scaffold vars for the active workflow run, if any.
func (m *SessionPolicy) ScaffoldVarsForSession(ctx context.Context, sessionID string) (map[string]any, error) {
	if m == nil {
		return nil, nil
	}
	active, err := m.activeRunForPolicy(ctx, sessionID)
	if err != nil || active == nil {
		return nil, err
	}
	vars, err := m.Runs.GetScaffoldVars(ctx, active.ID)
	if err != nil {
		return nil, runstate.Unread("variables of run", err)
	}
	return vars, nil
}
