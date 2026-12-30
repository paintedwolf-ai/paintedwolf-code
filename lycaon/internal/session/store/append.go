package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/pkg/api"
)

func duplicateMessageID(id string) error {
	id = strings.TrimSpace(id)
	if id == "" {
		return ErrDuplicateMessageID
	}
	return fmt.Errorf("%w: %s", ErrDuplicateMessageID, id)
}

func rejectDuplicateAppendIDs(msgs []api.Message) error {
	seen := make(map[string]struct{}, len(msgs))
	for _, msg := range msgs {
		id := strings.TrimSpace(msg.ID)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			return duplicateMessageID(id)
		}
		seen[id] = struct{}{}
	}
	return nil
}

// appendsActivity reports whether an append shows in the chat's transcript,
// which is what advances activity_at. Hidden host rows and span bookkeeping,
// including a phase's explain note, change only the record.
func appendsActivity(msgs []api.Message) bool {
	for _, msg := range msgs {
		if !api.IsInternalTranscriptMessage(msg) && !api.IsWorkflowBoundaryMessage(msg) && !api.IsWorkflowExplainMessage(msg) {
			return true
		}
	}
	return false
}

// ErrWorkflowRunStampRequired is returned when a progress row lacks workflow_run_id.
var ErrWorkflowRunStampRequired = errors.New("workflow_run_id required for progress transcript rows")

func requireWorkflowRunStamp(msg api.Message) error {
	if !api.IsProgressUpdateMessage(msg) && !api.IsProgressCompleteMessage(msg) {
		return nil
	}
	if strings.TrimSpace(msg.WorkflowRunID) != "" {
		return nil
	}
	kind := strings.TrimSpace(string(msg.Kind))
	if kind == "" {
		kind = "progress"
	}
	return fmt.Errorf("%w (%s)", ErrWorkflowRunStampRequired, kind)
}

// takeCallDecisionsTx puts the first waiting decision of a call into the
// result that is being recorded. The later ones wait for their own messages.
func takeCallDecisionsTx(ctx context.Context, tx *sql.Tx, sessionID string, msg *api.Message) error {
	if msg == nil || msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
		return nil
	}
	toolCallID := strings.TrimSpace(msg.ToolResult.ToolCallID)
	if toolCallID == "" {
		return nil
	}
	qtx := db.New(tx)
	rows, err := qtx.ListCallCheckpointDecisions(ctx, db.ListCallCheckpointDecisionsParams{
		SessionID: sessionID, ToolCallID: toolCallID,
	})
	if err != nil || len(rows) == 0 {
		return err
	}
	decisions, err := decodeDecisions(rows)
	if err != nil {
		return err
	}
	msg.ToolResult.CheckpointDecision = &decisions[0]
	if err := qtx.DeleteCheckpointDecisionStamp(ctx, db.DeleteCheckpointDecisionStampParams{
		SessionID: sessionID, CheckpointID: decisions[0].CheckpointID,
	}); err != nil || len(decisions) == 1 {
		return err
	}
	msg.ToolResult.AddFurtherDecision(&decisions[len(decisions)-1])
	return qtx.MarkCallCheckpointDecisionsLate(ctx, db.MarkCallCheckpointDecisionsLateParams{
		SessionID: sessionID, ToolCallID: toolCallID,
	})
}

// ShowFurtherDecisionTx updates the human view and its search entries in the
// decision transaction. The original result stays fixed for model requests.
func ShowFurtherDecisionTx(ctx context.Context, tx *sql.Tx, sessionID, id string, decision *api.CheckpointDecisionMeta) error {
	q := db.New(tx)
	msg, err := readMessageByIDTx(ctx, q, sessionID, id)
	if err != nil {
		return err
	}
	if msg.Role != api.MessageRoleTool || msg.ToolResult == nil {
		return fmt.Errorf("invalid tool result on message %s", id)
	}
	projectID, err := q.GetSessionProjectID(ctx, sessionID)
	if err != nil {
		return err
	}
	msg.ToolResult.AddFurtherDecision(decision)
	updated, err := json.Marshal(msg.ToolResult)
	if err != nil {
		return err
	}
	if err := q.UpdateMessageToolResult(ctx, db.UpdateMessageToolResultParams{
		ToolResultJson: db.NullString(string(updated)), ID: id, SessionID: sessionID,
	}); err != nil {
		return err
	}
	return search.SyncMessageWriteThrough(ctx, tx, projectID, sessionID, msg)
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
