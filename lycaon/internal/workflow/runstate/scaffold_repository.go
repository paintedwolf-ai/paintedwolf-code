package runstate

import (
	"context"
	"database/sql"
)

type ScaffoldRepository interface {
	GetVars(ctx context.Context, sessionID string) (map[string]any, error)
	// ChangeVars stores what change makes of the current vars, in one write
	// transaction. A nil result leaves them as they are.
	ChangeVars(ctx context.Context, sessionID string, change func(vars map[string]any) map[string]any) error
	// ChangeVarsTx does the same inside the caller's transaction.
	ChangeVarsTx(ctx context.Context, tx *sql.Tx, sessionID string, change func(vars map[string]any) map[string]any) error
	// UnfinishedBlueprintLaunches lists chats that a launch stored and never filled.
	UnfinishedBlueprintLaunches(ctx context.Context) ([]string, error)
}
