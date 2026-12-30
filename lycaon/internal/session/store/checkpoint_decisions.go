package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/pkg/api"
)

// ShowFurtherDecisionTx updates the human view and its search entries in the
// decision transaction. The original result stays fixed for model requests.
func ShowFurtherDecisionTx(ctx context.Context, tx *sql.Tx, sessionID, toolCallID string, decision *api.CheckpointDecisionMeta) (bool, error) {
	q := db.New(tx)
	id, err := q.GetToolResultMessageID(ctx, db.GetToolResultMessageIDParams{
		SessionID: sessionID, ToolCallID: db.NullString(toolCallID),
	})
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	msg, err := readMessageByIDTx(ctx, q, sessionID, id)
	if err != nil {
		return false, err
	}
	if msg.Role != api.MessageRoleTool || msg.ToolResult == nil || msg.ToolResult.ToolCallID != toolCallID {
		return false, fmt.Errorf("invalid tool result on message %s", id)
	}
	projectID, err := q.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return false, err
	}
	msg.ToolResult.AddFurtherDecision(decision)
	updated, err := json.Marshal(msg.ToolResult)
	if err != nil {
		return false, err
	}
	if err := q.UpdateMessageToolResult(ctx, db.UpdateMessageToolResultParams{
		ToolResultJson: db.NullString(string(updated)), ID: id, SessionID: sessionID,
	}); err != nil {
		return false, err
	}
	return true, search.SyncMessageWriteThrough(ctx, tx, projectID, sessionID, msg)
}

// A stale rewrite can already carry a later decision than the original one.
func carryCheckpointDecisions(msg *api.Message, raw string) error {
	if msg.ToolResult == nil || raw == "" {
		return nil
	}
	var stored api.ToolResult
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return fmt.Errorf("read recorded decisions: %w", err)
	}
	result := *msg.ToolResult
	result.CheckpointDecision = stored.CheckpointDecision
	result.RecordedDecision = stored.RecordedDecision
	result.FurtherDecision = stored.FurtherDecision
	msg.ToolResult = &result
	return nil
}
