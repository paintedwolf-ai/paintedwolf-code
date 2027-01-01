package runstate

import (
	"context"
	"database/sql"
)

type ScaffoldRepository interface {
	GetVars(ctx context.Context, sessionID string) (map[string]any, error)
	UpsertVars(ctx context.Context, sessionID string, vars map[string]any) error
	// InsertVarsTx stores a new chat's vars with the chat itself.
	InsertVarsTx(ctx context.Context, tx *sql.Tx, sessionID string, vars map[string]any) error
	// UpdateVarsTx changes a chat's vars in the caller's transaction.
	UpdateVarsTx(ctx context.Context, tx *sql.Tx, sessionID string, change func(map[string]any) map[string]any) error
	// UnfinishedBlueprintLaunches lists chats that a launch stored and never filled.
	UnfinishedBlueprintLaunches(ctx context.Context) ([]string, error)
}
