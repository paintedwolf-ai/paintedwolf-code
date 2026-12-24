package runstate

import "context"

type ScaffoldRepository interface {
	GetVars(ctx context.Context, sessionID string) (map[string]any, error)
	// ChangeVars stores what change makes of the current vars, in one write
	// transaction. A nil result leaves them as they are.
	ChangeVars(ctx context.Context, sessionID string, change func(vars map[string]any) map[string]any) error
}
