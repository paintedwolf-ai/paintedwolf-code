package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
)

// RewindStatus is the journal state of one session rewind operation.
type RewindStatus string

const (
	RewindPrepared     RewindStatus = "prepared"
	RewindApplying     RewindStatus = "applying"
	RewindFilesApplied RewindStatus = "files_applied"
	RewindRolledBack   RewindStatus = "rolled_back"
	RewindDiverged     RewindStatus = "diverged"
	RewindCommitted    RewindStatus = "committed"
)

type RewindOperation struct {
	ID              string
	SessionID       string
	AnchorMessageID string
	InputDigest     string
	ProjectDir      string

	Status       RewindStatus
	Error        string
	ResponseJSON string
	// CheckpointAnchorIDs retains the committed cleanup worklist across interruptions.
	CheckpointAnchorIDs []string
}

// RewindOperationSweepItem identifies committed journal and anchor cleanup.
type RewindOperationSweepItem struct {
	ID              string
	SessionID       string
	AnchorMessageID string
	ProjectDir      string

	CheckpointAnchorIDs []string
	CreatedAt           time.Time
}

func encodeCheckpointAnchorIDs(ids []string) (string, error) {
	if len(ids) == 0 {
		return "[]", nil
	}
	raw, err := json.Marshal(ids)
	if err != nil {
		return "", fmt.Errorf("encode checkpoint anchor ids: %w", err)
	}
	return string(raw), nil
}

func decodeCheckpointAnchorIDs(raw string) ([]string, error) {
	var ids []string
	if err := json.Unmarshal([]byte(raw), &ids); err != nil {
		return nil, fmt.Errorf("decode checkpoint anchor ids: %w", err)
	}
	if ids == nil {
		return nil, fmt.Errorf("checkpoint anchor ids must be an array")
	}
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("checkpoint anchor id is empty")
		}
	}
	return ids, nil
}

func (r *sqlRewind) PrepareRewind(ctx context.Context, op RewindOperation) error {
	if r == nil || r.core == nil || r.core.db == nil {
		return fmt.Errorf("rewind store not configured")
	}
	anchorIDsJSON, err := encodeCheckpointAnchorIDs(op.CheckpointAnchorIDs)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	rows, err := r.core.queries.PrepareRewindOperation(ctx, db.PrepareRewindOperationParams{
		ID: op.ID, SessionID: op.SessionID, AnchorMessageID: op.AnchorMessageID,
		InputDigest: op.InputDigest, ProjectDir: op.ProjectDir,
		CheckpointAnchorIdsJson: anchorIDsJSON,
		CreatedAt:               now, UpdatedAt: now,
	})
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("rewind operation already exists")
	}
	return nil
}

func (r *sqlRewind) GetRewindOperation(ctx context.Context, id string) (*RewindOperation, error) {
	if r == nil || r.core == nil || r.core.db == nil {
		return nil, fmt.Errorf("rewind store not configured")
	}
	row, err := r.core.queries.GetRewindOperation(ctx, id)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	anchorIDs, err := decodeCheckpointAnchorIDs(row.CheckpointAnchorIdsJson)
	if err != nil {
		return nil, err
	}
	return &RewindOperation{
		ID: row.ID, SessionID: row.SessionID, AnchorMessageID: row.AnchorMessageID,
		InputDigest: row.InputDigest, ProjectDir: row.ProjectDir,
		Status: RewindStatus(row.Status), Error: row.Error, ResponseJSON: row.ResponseJson,
		CheckpointAnchorIDs: anchorIDs,
	}, nil
}

func (r *sqlRewind) SetRewindPhase(ctx context.Context, id string, status RewindStatus, detail string) error {
	if r == nil || r.core == nil || r.core.db == nil {
		return fmt.Errorf("rewind store not configured")
	}
	switch status {
	case RewindApplying, RewindFilesApplied, RewindRolledBack, RewindDiverged:
	default:
		return fmt.Errorf("invalid rewind phase %q", status)
	}
	rows, err := r.core.queries.SetRewindOperationPhase(ctx, db.SetRewindOperationPhaseParams{
		Status: string(status), Error: strings.TrimSpace(detail),
		UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano), ID: id,
	})
	if err != nil {
		return err
	}
	if rows != 1 {
		return fmt.Errorf("rewind operation %s not mutable", id)
	}
	return nil
}

func (r *sqlRewind) CommitRewind(ctx context.Context, id, sessionID, anchorMessageID string, response api.RewindSessionResponse) (int, error) {
	if r == nil {
		return 0, fmt.Errorf("rewind store not configured")
	}
	return commitRewindSQL(ctx, r.core, id, sessionID, anchorMessageID, response)
}

func commitRewindSQL(ctx context.Context, s *sqlCore, id, sessionID, anchorMessageID string, response api.RewindSessionResponse) (int, error) {
	if s == nil || s.db == nil {
		return 0, fmt.Errorf("rewind store not configured")
	}
	unlock := s.lockMutation(sessionID)
	defer unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	queries := s.queries.WithTx(tx)
	status, err := queries.GetRewindOperationStatus(ctx, db.GetRewindOperationStatusParams{
		ID: id, SessionID: sessionID, AnchorMessageID: anchorMessageID,
	})
	if err != nil {
		return 0, err
	}
	if RewindStatus(status) == RewindCommitted {
		return 0, nil
	}
	if RewindStatus(status) != RewindFilesApplied {
		return 0, fmt.Errorf("rewind operation %s is %s", id, status)
	}
	removed, sess, spillRefs, err := truncateMessagesTx(ctx, s, tx, sessionID, anchorMessageID)
	if err != nil {
		return 0, err
	}
	rootID, err := queries.GetRootSessionID(ctx, sessionID)
	if err != nil {
		return 0, err
	}
	nowStamp := time.Now().UTC().Format(time.RFC3339Nano)
	if err := queries.DeleteSessionProgressItems(ctx, rootID); err != nil {
		return 0, err
	}
	if err := queries.BumpSessionProgressOnClear(ctx, db.BumpSessionProgressOnClearParams{
		UpdatedAt: nowStamp, SessionID: rootID,
	}); err != nil {
		return 0, err
	}
	if _, err := queries.CancelQueuedPromptSubmissionsBySession(ctx, db.CancelQueuedPromptSubmissionsBySessionParams{
		CompletedAt: db.NullString(nowStamp),
		SessionID:   sessionID,
	}); err != nil {
		return 0, err
	}
	// The calls that armed the session's waits are among the removed messages.
	if err := awaitstore.RetireSessionIn(ctx, tx, sessionID, "interrupted", "session rewind"); err != nil {
		return 0, err
	}
	if err := interruptCanceledTurns(ctx, queries); err != nil {
		return 0, err
	}
	if err := queries.ReleaseSessionQueue(ctx, sessionID); err != nil {
		return 0, err
	}
	if err := enqueueSessionEvent(ctx, s, tx, sess, api.SessionEventActionUpdated); err != nil {
		return 0, err
	}
	response.TruncatedMessageCount = int(removed)
	raw, err := json.Marshal(response)
	if err != nil {
		return 0, err
	}
	rows, err := queries.CommitRewindOperation(ctx, db.CommitRewindOperationParams{
		ResponseJson: sql.NullString{String: string(raw), Valid: true},
		UpdatedAt:    time.Now().UTC().Format(time.RFC3339Nano), ID: id,
	})
	if err != nil {
		return 0, err
	}
	if rows != 1 {
		return 0, fmt.Errorf("rewind operation %s lost its commit claim", id)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	reclaimUnreferencedSpills(ctx, s, spillRefs)
	s.outbox.Notify()
	return int(removed), nil
}

func rewindOperationFromRow(row db.ListRewindOperationsForRecoveryRow) (RewindOperation, error) {
	anchorIDs, err := decodeCheckpointAnchorIDs(row.CheckpointAnchorIdsJson)
	if err != nil {
		return RewindOperation{}, err
	}
	return RewindOperation{
		ID: row.ID, SessionID: row.SessionID, AnchorMessageID: row.AnchorMessageID,
		InputDigest: row.InputDigest, ProjectDir: row.ProjectDir,
		Status: RewindStatus(row.Status), Error: row.Error, ResponseJSON: row.ResponseJson,
		CheckpointAnchorIDs: anchorIDs,
	}, nil
}

// RewindOperationsForRecovery lists the rewinds that an ended app left open.
func (r *sqlRewind) RewindOperationsForRecovery(ctx context.Context) ([]RewindOperation, error) {
	rows, err := r.core.queries.ListRewindOperationsForRecovery(ctx)
	if err != nil {
		return nil, err
	}
	return bootrecovery.Read("rewind", rows, func(row db.ListRewindOperationsForRecoveryRow) string { return row.ID }, rewindOperationFromRow)
}

// RewindOperationsForRecoverySession scopes RewindOperationsForRecovery to
// one session, for on-demand repair after a panic caught mid-rewind.
func (r *sqlRewind) RewindOperationsForRecoverySession(ctx context.Context, sessionID string) ([]RewindOperation, error) {
	rows, err := r.core.queries.ListRewindOperationsForRecoverySession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	return bootrecovery.Read("rewind", rows, func(row db.ListRewindOperationsForRecoverySessionRow) string { return row.ID }, func(row db.ListRewindOperationsForRecoverySessionRow) (RewindOperation, error) {
		return rewindOperationFromRow(db.ListRewindOperationsForRecoveryRow(row))
	})
}

// CommittedRewindOperationsForSweep lists committed rewinds awaiting the
// boot-only disk GC pass (see Manager.sweepCommittedRewinds).
func (r *sqlRewind) CommittedRewindOperationsForSweep(ctx context.Context) ([]RewindOperationSweepItem, error) {
	rows, err := r.core.queries.ListCommittedRewindOperationsForSweep(ctx)
	if err != nil {
		return nil, err
	}
	return bootrecovery.Read("rewind", rows, func(row db.ListCommittedRewindOperationsForSweepRow) string { return row.ID }, func(row db.ListCommittedRewindOperationsForSweepRow) (RewindOperationSweepItem, error) {
		anchorIDs, err := decodeCheckpointAnchorIDs(row.CheckpointAnchorIdsJson)
		if err != nil {
			return RewindOperationSweepItem{}, err
		}
		createdAt, err := db.ParseTime(row.CreatedAt)
		if err != nil {
			return RewindOperationSweepItem{}, err
		}
		return RewindOperationSweepItem{
			ID: row.ID, SessionID: row.SessionID, AnchorMessageID: row.AnchorMessageID,
			ProjectDir:          row.ProjectDir,
			CheckpointAnchorIDs: anchorIDs, CreatedAt: createdAt,
		}, nil
	})
}

// DeleteRewindOperation removes one committed rewind row once its retention
// window (olderThan) has passed. A no-op (not an error) if the row already
// moved past 'committed', or hasn't aged out yet.
func (r *sqlRewind) DeleteRewindOperation(ctx context.Context, id string, olderThan time.Time) error {
	if r == nil || r.core == nil || r.core.db == nil {
		return fmt.Errorf("rewind store not configured")
	}
	_, err := r.core.queries.DeleteRewindOperation(ctx, db.DeleteRewindOperationParams{
		ID: id, CreatedAt: olderThan.UTC().Format(time.RFC3339Nano),
	})
	return err
}
