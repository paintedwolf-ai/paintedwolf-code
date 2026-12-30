package hitl

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/lycaon/lycaon/internal/timelayout"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

type preparedApprovalOperation struct {
	CheckpointID string
	SessionID    string
	Option       ApprovalOption
	// authorityFormat marks Option as the display of native authority.
	authorityFormat string
}

func (s *SQLStore) prepareApprovalOperation(ctx context.Context, checkpointID, sessionID string, approved approvedAuthority) error {
	params, err := approved.operation(checkpointID, sessionID)
	if err != nil {
		return err
	}
	rows, err := s.queries.PrepareApprovalOperation(ctx, params)
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("approval operation %s is already active", checkpointID)
	}
	return nil
}

func (s *SQLStore) commitApprovalOperation(
	ctx context.Context,
	row StoredCheckpoint,
	result *DecisionResult,
	resolvedAt time.Time,
	resolution Resolution,
	seal func(*sql.Tx) error,
) (bool, error) {
	resultJSON, err := checkpointResultJSON(result, nil)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	qtx := s.queries.WithTx(tx)
	checkpointRows, err := qtx.CommitApprovalCheckpoint(ctx, db.CommitApprovalCheckpointParams{
		ResultJson:         resultJSON,
		CarriesGuidance:    carriesGuidance(result, nil),
		ResolvedAt:         db.NullString(timelayout.Format(resolvedAt)),
		ResolvedBy:         db.NullString(resolution.By),
		ResolvedByPersonID: db.NullString(resolution.PersonID),
		ID:                 row.ID,
		SessionID:          row.SessionID,
	})
	if err != nil {
		return false, err
	}
	if checkpointRows != 1 {
		return false, ErrCheckpointNotPending
	}
	operationRows, err := qtx.CommitApprovalOperation(ctx, db.CommitApprovalOperationParams{
		CommittedAt:  db.NullString(timelayout.Format(resolvedAt)),
		CheckpointID: row.ID,
	})
	if err != nil {
		return false, err
	}
	if operationRows != 1 {
		return false, fmt.Errorf("approval operation %s is not prepared", row.ID)
	}
	committed := row
	committed.Status = api.CheckpointStatusApproved
	committed.Result = result
	committed.ResolvedAt = &resolvedAt
	committed.Resolution = &resolution
	if err := recordCheckpointDecisionTx(ctx, tx, committed, api.CheckpointStatusApproved); err != nil {
		return false, err
	}
	if seal != nil {
		if err := seal(tx); err != nil {
			return false, err
		}
	}
	viaOutbox := s.outbox != nil
	if err := s.enqueueCheckpointTx(ctx, tx, committed); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if viaOutbox {
		s.outbox.Notify()
	}
	return viaOutbox, nil
}

// recordCheckpointDecisionTx stages a decision for the model. The first one
// made before the call's result is recorded goes with that result; every other
// one gets its own message.
func recordCheckpointDecisionTx(ctx context.Context, tx *sql.Tx, row StoredCheckpoint, status api.CheckpointStatus) error {
	toolCallID := checkpointToolCallID(row)
	if toolCallID == "" {
		return nil
	}
	decision := checkpointDecisionMeta(row, status)
	afterResult, err := showOnRecordedResultTx(ctx, tx, row.SessionID, toolCallID, &decision)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(decision)
	if err != nil {
		return err
	}
	var late int64
	if afterResult {
		late = 1
	}
	return db.New(tx).InsertCheckpointDecisionStamp(ctx, db.InsertCheckpointDecisionStampParams{
		SessionID: row.SessionID, CheckpointID: row.ID, ToolCallID: toolCallID, DecisionJson: string(raw),
		AfterResult: late, CreatedAt: timelayout.Format(time.Now().UTC()),
	})
}

// showOnRecordedResultTx shows people the decision on the call's result and
// reports whether that result is recorded. What the model reads of it stays.
func showOnRecordedResultTx(ctx context.Context, tx *sql.Tx, sessionID, toolCallID string, decision *api.CheckpointDecisionMeta) (bool, error) {
	qtx := db.New(tx)
	rows, err := qtx.ListSessionToolResults(ctx, sessionID)
	if err != nil {
		return false, err
	}
	for _, message := range rows {
		var result api.ToolResult
		if err := json.Unmarshal([]byte(message.ToolResultJson.String), &result); err != nil || result.ToolCallID != toolCallID {
			continue
		}
		result.AddFurtherDecision(decision)
		updated, err := json.Marshal(result)
		if err != nil {
			return false, err
		}
		return true, qtx.UpdateMessageToolResult(ctx, db.UpdateMessageToolResultParams{
			ToolResultJson: db.NullString(string(updated)), ID: message.ID, SessionID: sessionID,
		})
	}
	return false, nil
}

func (s *SQLStore) rollbackApprovalOperation(ctx context.Context, checkpointID string) error {
	return s.queries.RollbackApprovalOperation(ctx, db.RollbackApprovalOperationParams{
		RolledBackAt: db.NullString(timelayout.Format(time.Now().UTC())), CheckpointID: checkpointID,
	})
}

func (s *SQLStore) eachPreparedApprovalOperation(ctx context.Context, state toolcontract.ReviewStateAdmission, visit func(preparedApprovalOperation) error) error {
	return s.withAuthoritySnapshot(ctx, func(snapshot authoritySnapshot) error {
		return snapshot.queries.ScanPreparedApprovalOperations(ctx, func(row db.ListPreparedApprovalOperationsRow) error {
			op := preparedApprovalOperation{CheckpointID: row.CheckpointID, SessionID: row.SessionID, authorityFormat: row.AuthorityFormat}
			if err := json.Unmarshal([]byte(row.OptionJson), &op.Option); err != nil {
				return fmt.Errorf("decode approval operation %s: %w", op.CheckpointID, err)
			}
			if op.authorityFormat != "" {
				option, release, err := snapshot.approvedOption(ctx, state, operationAuthoritySource(op.CheckpointID), op.Option)
				if err != nil {
					return err
				}
				defer release()
				op.Option = option
			}
			return visit(op)
		})
	})
}
