package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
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

// carryCheckpointDecisions preserves settled decisions across stale row writes.
func carryCheckpointDecisions(msg *api.Message, storedToolResultJSON string) {
	if msg == nil || msg.ToolResult == nil || strings.TrimSpace(storedToolResultJSON) == "" {
		return
	}
	var stored api.ToolResult
	if err := json.Unmarshal([]byte(storedToolResultJSON), &stored); err != nil {
		return
	}
	if msg.ToolResult.CheckpointDecision == nil || (stored.FurtherDecision && !msg.ToolResult.FurtherDecision) {
		msg.ToolResult.CheckpointDecision = stored.CheckpointDecision
		msg.ToolResult.RecordedDecision = stored.RecordedDecision
		msg.ToolResult.FurtherDecision = stored.FurtherDecision
	}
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
