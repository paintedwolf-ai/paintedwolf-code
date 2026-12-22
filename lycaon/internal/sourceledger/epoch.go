package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/pkg/api"
)

// Closed set of change classes carried on source_changes rows for file_change parity.
const (
	ChangeClassEdit             = "edit"
	ChangeClassCreate           = "create"
	ChangeClassDelete           = "delete"
	ChangeClassRename           = "rename"
	ChangeClassSymlinkReplace   = "symlink_replace"
	ChangeClassPermissionChange = "permission_change"
)

// DeriveChangeClass resolves the closed change_class value for a ledger effect.
// Explicit parity classes (symlink_replace, permission_change) take precedence
// and are carried on the effect row itself, never as a second row.
func DeriveChangeClass(op api.SourceChangeOp, entryKind, explicit string) string {
	switch strings.TrimSpace(explicit) {
	case ChangeClassEdit, ChangeClassCreate, ChangeClassDelete, ChangeClassRename,
		ChangeClassSymlinkReplace, ChangeClassPermissionChange:
		return strings.TrimSpace(explicit)
	}
	if entryKind == EntryKindLink && op != api.SourceChangeOpDelete {
		return ChangeClassSymlinkReplace
	}
	switch op {
	case api.SourceChangeOpCreate:
		return ChangeClassCreate
	case api.SourceChangeOpDelete:
		return ChangeClassDelete
	case api.SourceChangeOpRename:
		return ChangeClassRename
	default:
		return ChangeClassEdit
	}
}

// RootEffectsSnapshot is a single-transaction read of the project's opaque
// source-history epoch, current ordinal revision, and ordered effects for one root.
type RootEffectsSnapshot struct {
	Epoch   string
	Ordinal int64
	Effects []Effect
}

// ResetCursorError reports that a caller's held epoch does not match the
// project's current source-history epoch. Epochs are opaque and compared only
// for equality, never ordered.
type ResetCursorError struct {
	HeldEpoch    string
	CurrentEpoch string
}

func (e *ResetCursorError) Error() string {
	return fmt.Sprintf("source history epoch reset: held %q, current %q", e.HeldEpoch, e.CurrentEpoch)
}

// ensureProjectEpochTx returns the project's opaque source-history epoch inside
// the active write transaction, minting a new UUID when none is set yet.
func ensureProjectEpochTx(ctx context.Context, tx *sql.Tx, projectID string) (string, error) {
	var epoch string
	err := tx.QueryRowContext(ctx, `SELECT source_history_epoch FROM projects WHERE id = ?`, projectID).Scan(&epoch)
	if err != nil {
		return "", fmt.Errorf("read project source_history_epoch: %w", err)
	}
	if epoch != "" {
		return epoch, nil
	}
	epoch = uuid.NewString()
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET source_history_epoch = ? WHERE id = ?`, epoch, projectID); err != nil {
		return "", fmt.Errorf("init project source_history_epoch: %w", err)
	}
	return epoch, nil
}

// ensureProjectEpochWithDB reads or mints the project's epoch using any queryable
// handle (typically *sql.Tx or *db.Queries' underlying DBTX).
func ensureProjectEpochQuery(ctx context.Context, q *db.Queries, cache *TxBatchCache, projectID string) (string, error) {
	if cache != nil {
		if ep, ok := cache.projectEpoch[projectID]; ok && ep != "" {
			return ep, nil
		}
		if cache.tx != nil {
			ep, err := ensureProjectEpochTx(ctx, cache.tx, projectID)
			if err != nil {
				return "", err
			}
			if cache.projectEpoch == nil {
				cache.projectEpoch = make(map[string]string)
			}
			cache.projectEpoch[projectID] = ep
			return ep, nil
		}
	}
	return ensureProjectEpochDB(ctx, q, projectID)
}

// ResetSourceHistory resets a project's source-history ordinal to 0, clears
// prior-epoch effects, and mints a new opaque epoch unequal to the previous one.
func (s *Store) ResetSourceHistory(ctx context.Context, projectID string) (string, error) {
	return s.resetSourceHistory(ctx, projectID, "")
}

// resetSourceHistory performs the reset in one transaction. When requestedEpoch
// is empty, a fresh UUID unequal to the old epoch is minted.
func (s *Store) resetSourceHistory(ctx context.Context, projectID, requestedEpoch string) (string, error) {
	if s == nil || s.sqlDB == nil {
		return "", fmt.Errorf("ledger not configured")
	}
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	var oldEpoch string
	if err := tx.QueryRowContext(ctx, `SELECT source_history_epoch FROM projects WHERE id = ?`, projectID).Scan(&oldEpoch); err != nil {
		return "", fmt.Errorf("read current source_history_epoch: %w", err)
	}
	newEpoch := strings.TrimSpace(requestedEpoch)
	if newEpoch == "" || newEpoch == oldEpoch {
		for {
			newEpoch = uuid.NewString()
			if newEpoch != oldEpoch {
				break
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM source_effects WHERE project_id = ?`, projectID); err != nil {
		return "", fmt.Errorf("clear source_effects on reset: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET source_history_epoch = ?, source_history_ordinal = 0 WHERE id = ?`, newEpoch, projectID); err != nil {
		return "", fmt.Errorf("reset project source history epoch: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return newEpoch, nil
}

// QueryRootEffects reads the project's (epoch, ordinal) revision and ordered
// source_effects for one root and branch within a single read transaction snapshot.
// When heldEpoch is non-empty and unequal to the current epoch, it returns
// *ResetCursorError before filtering by afterSeq.
func (s *History) QueryRootEffects(
	ctx context.Context,
	projectID string,
	branch sourcebranch.ID,
	rootID string,
	heldEpoch string,
	afterSeq int64,
	limit int,
) (RootEffectsSnapshot, error) {
	if s == nil || s.sqlDB == nil {
		return RootEffectsSnapshot{}, fmt.Errorf("ledger not configured")
	}
	if limit <= 0 || limit > 10000 {
		limit = 10000
	}
	tx, err := s.sqlDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return RootEffectsSnapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var snap RootEffectsSnapshot
	err = tx.QueryRowContext(ctx, `SELECT source_history_epoch, source_history_ordinal FROM projects WHERE id = ?`, projectID).
		Scan(&snap.Epoch, &snap.Ordinal)
	if errors.Is(err, sql.ErrNoRows) {
		return RootEffectsSnapshot{}, ErrHistoryNotFound
	}
	if err != nil {
		return RootEffectsSnapshot{}, fmt.Errorf("read source history snapshot revision: %w", err)
	}
	if heldEpoch != "" && heldEpoch != snap.Epoch {
		return snap, &ResetCursorError{HeldEpoch: heldEpoch, CurrentEpoch: snap.Epoch}
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT
			e.id, e.project_id, e.operation_id, e.file_id,
			COALESCE(e.before_version_id, ''), e.after_version_id,
			e.root_id, e.path, e.from_root_id, e.from_path,
			e.op, e.entry_kind, e.ordinal, e.epoch, e.change_class, e.created_ts,
			o.branch_id, o.origin, o.cause, o.actor_label,
			o.session_id, o.job_id, o.turn, o.tool_call_id, o.tool_name,
			o.batch_id, o.capture_quality,
			COALESCE(o.git_transition_id, ''), COALESCE(o.command_window_id, '')
		FROM source_effects e
		JOIN source_operations o ON o.id = e.operation_id
		WHERE e.project_id = ?
		  AND e.root_id = ?
		  AND o.branch_id = ?
		  AND e.ordinal > ?
		ORDER BY e.ordinal ASC
		LIMIT ?
	`, projectID, rootID, branch.String(), afterSeq, limit)
	if err != nil {
		return RootEffectsSnapshot{}, fmt.Errorf("query root source effects: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			id, projID, opID, fileID                                       string
			beforeVID, afterVID, rID, p, fromRootID, fromPath              string
			op, entryKind, epoch, changeClass, createdTS                   string
			ordinal                                                        int64
			branchID, origin, cause, actorLabel                            string
			sessionID, jobID, toolCallID, toolName, batchID, captureQual   string
			gitTransitionID, commandWindowID                               string
			turn                                                           int64
		)
		if err := rows.Scan(
			&id, &projID, &opID, &fileID,
			&beforeVID, &afterVID,
			&rID, &p, &fromRootID, &fromPath,
			&op, &entryKind, &ordinal, &epoch, &changeClass, &createdTS,
			&branchID, &origin, &cause, &actorLabel,
			&sessionID, &jobID, &turn, &toolCallID, &toolName,
			&batchID, &captureQual,
			&gitTransitionID, &commandWindowID,
		); err != nil {
			return RootEffectsSnapshot{}, err
		}
		eff := effectFromFields(effectFieldsOf(
			id, projID, opID, fileID, beforeVID, afterVID,
			rID, p, fromRootID, fromPath, op, entryKind, ordinal, createdTS,
			branchID, origin, cause, actorLabel, sessionID, jobID, turn,
			toolCallID, toolName, batchID, captureQual, gitTransitionID, commandWindowID,
		))
		if epoch == "" {
			epoch = snap.Epoch
		}
		eff.Epoch = epoch
		eff.ChangeClass = DeriveChangeClass(eff.Op, eff.EntryKind, changeClass)
		snap.Effects = append(snap.Effects, eff)
	}
	if err := rows.Err(); err != nil {
		return RootEffectsSnapshot{}, err
	}
	if err := s.walk.hydrateEffectAuthors(ctx, projectID, snap.Effects); err != nil {
		return RootEffectsSnapshot{}, err
	}
	return snap, nil
}

// ensureProjectEpochDB reads or mints the project's epoch using the store's DB handle
// when no TxBatchCache is active.
func ensureProjectEpochDB(ctx context.Context, q *db.Queries, projectID string) (string, error) {
	// db.Queries wraps db.DBTX; use the generated GetProjectSourceHistoryEpoch /
	// SetProjectSourceHistoryEpoch queries.
	epoch, err := q.GetProjectSourceHistoryEpoch(ctx, projectID)
	if err != nil {
		return "", fmt.Errorf("read project source_history_epoch: %w", err)
	}
	if epoch != "" {
		return epoch, nil
	}
	epoch = uuid.NewString()
	if err := q.SetProjectSourceHistoryEpoch(ctx, db.SetProjectSourceHistoryEpochParams{
		SourceHistoryEpoch: epoch,
		ID:                 projectID,
	}); err != nil {
		return "", fmt.Errorf("init project source_history_epoch: %w", err)
	}
	return epoch, nil
}

// formatTimestampRFC3339 formats a ledger timestamp consistently for source_changes.
func formatTimestampRFC3339(ts time.Time) string {
	return ts.UTC().Format(time.RFC3339Nano)
}
