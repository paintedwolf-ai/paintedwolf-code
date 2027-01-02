package persistence

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/timelayout"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// SessionScaffoldSQLStore implements runstate.ScaffoldRepository against SQLite.
type SessionScaffoldSQLStore struct {
	db      db.Handle
	queries *db.Queries
}

// NewSessionScaffoldSQLStore creates a session workflow scaffold store.
func NewSessionScaffoldSQLStore(database db.Handle) *SessionScaffoldSQLStore {
	return &SessionScaffoldSQLStore{db: database, queries: db.New(database)}
}

// GetVars returns session workflow scaffold vars.
func (s *SessionScaffoldSQLStore) GetVars(ctx context.Context, sessionID string) (map[string]any, error) {
	if s == nil || s.queries == nil {
		return map[string]any{}, nil
	}
	return readScaffoldVars(ctx, s.queries, sessionID)
}

func readScaffoldVars(ctx context.Context, queries *db.Queries, sessionID string) (map[string]any, error) {
	raw, err := queries.GetSessionScaffoldVars(ctx, sessionID)
	if db.IsNoRows(err) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	vars := map[string]any{}
	if strings.TrimSpace(raw) == "" || raw == "{}" {
		return vars, nil
	}
	if err := json.Unmarshal([]byte(raw), &vars); err != nil {
		return nil, fmt.Errorf("decode session workflow scaffold: %w", err)
	}
	return vars, nil
}

// ChangeVars reads and writes session workflow scaffold vars in one transaction.
func (s *SessionScaffoldSQLStore) ChangeVars(ctx context.Context, sessionID string, change func(vars map[string]any) map[string]any) error {
	if s == nil || s.queries == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := changeScaffoldVars(ctx, s.queries.WithTx(tx), sessionID, change); err != nil {
		return err
	}
	return tx.Commit()
}

// ChangeVarsTx is ChangeVars inside the caller's transaction.
func (s *SessionScaffoldSQLStore) ChangeVarsTx(ctx context.Context, tx *sql.Tx, sessionID string, change func(vars map[string]any) map[string]any) error {
	return changeScaffoldVars(ctx, s.queries.WithTx(tx), sessionID, change)
}

// UnfinishedBlueprintLaunches lists chats that a launch stored and never filled.
func (s *SessionScaffoldSQLStore) UnfinishedBlueprintLaunches(ctx context.Context) ([]string, error) {
	return s.queries.ListUnfinishedBlueprintLaunches(ctx, runstate.BlueprintLaunchingField)
}

// clearStartState removes the chat's proposal, its waiting plan or both with the
// start or exit that ends them.
func clearStartState(ctx context.Context, queries *db.Queries, sessionID string, proposal, waitingPlan bool) error {
	if !proposal && !waitingPlan {
		return nil
	}
	return changeScaffoldVars(ctx, queries, sessionID, func(vars map[string]any) map[string]any {
		return runstate.ClearWorkflowStartState(vars, proposal, waitingPlan)
	})
}

func changeScaffoldVars(ctx context.Context, queries *db.Queries, sessionID string, change func(vars map[string]any) map[string]any) error {
	vars, err := readScaffoldVars(ctx, queries, sessionID)
	if err != nil {
		return err
	}
	vars = change(vars)
	if vars == nil {
		return nil
	}
	payload, err := json.Marshal(vars)
	if err != nil {
		return err
	}
	return queries.UpsertSessionScaffoldVars(ctx, db.UpsertSessionScaffoldVarsParams{
		SessionID: sessionID,
		VarsJson:  string(payload),
		UpdatedAt: timelayout.Format(time.Now().UTC()),
	})
}
