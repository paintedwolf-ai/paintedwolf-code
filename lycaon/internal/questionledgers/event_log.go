// Package questionledgers owns the durable host ledgers for lifecycle events,
// worker decision transitions, and transactional presentation arbitration.
// Every ledger write runs inside the caller's committing transaction so a crash
// cannot separate a service fact from its ledger entry.
package questionledgers

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// EventInput describes one event to record in event_log inside the caller's
// committing transaction.
type EventInput struct {
	Kind              string
	TaskID            string
	RequirementID     string
	Round             int64
	SourceRecordID    string
	TaskOutcome       string
	RequirementState  string
	Reason            string
	PayloadJSON       string
	IsVerification    bool
	AuditReferenced   bool
	VisibleSessionIDs []string
	CreatedAt         time.Time
}

// AppendedEvent reports the durable identity of an event written to event_log.
type AppendedEvent struct {
	GlobalSeq   int64
	Epoch       string
	Inserted    bool
	SessionSeqs map[string]int64
}

// CurrentEpochTx returns the active opaque epoch of event_log, initializing
// one if the store has not yet minted an epoch.
func CurrentEpochTx(ctx context.Context, tx *sql.Tx) (string, error) {
	if tx == nil {
		return "", errors.New("questionledgers: transaction required")
	}
	var epoch string
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM event_log_state WHERE singleton = 1`).Scan(&epoch)
	if err == nil && epoch != "" {
		return epoch, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read event_log epoch: %w", err)
	}
	epoch = uuid.NewString()
	now := timelayout.Format(time.Now().UTC())
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO event_log_state (singleton, epoch, updated_at) VALUES (1, ?, ?)
		 ON CONFLICT(singleton) DO NOTHING`,
		epoch, now); err != nil {
		return "", fmt.Errorf("init event_log epoch: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT epoch FROM event_log_state WHERE singleton = 1`).Scan(&epoch); err != nil {
		return "", fmt.Errorf("reload event_log epoch: %w", err)
	}
	return epoch, nil
}

// ResetEpochTx mints a new opaque epoch for event_log. If nextEpoch is empty, a
// fresh UUID is generated. Epochs are opaque and compared only for equality.
func ResetEpochTx(ctx context.Context, tx *sql.Tx, nextEpoch string) (string, error) {
	if tx == nil {
		return "", errors.New("questionledgers: transaction required")
	}
	current, err := CurrentEpochTx(ctx, tx)
	if err != nil {
		return "", err
	}
	nextEpoch = strings.TrimSpace(nextEpoch)
	if nextEpoch == "" || nextEpoch == current {
		for {
			candidate := uuid.NewString()
			if candidate != current {
				nextEpoch = candidate
				break
			}
		}
	}
	now := timelayout.Format(time.Now().UTC())
	if _, err := tx.ExecContext(ctx,
		`UPDATE event_log_state SET epoch = ?, updated_at = ? WHERE singleton = 1`,
		nextEpoch, now); err != nil {
		return "", fmt.Errorf("reset event_log epoch: %w", err)
	}
	return nextEpoch, nil
}

// AppendEventTx writes one event to event_log in tx using the idempotency key
// (epoch, kind, COALESCE(task_id, ''), round, source_record_id) and allocates
// the next gap-free per-session seq for every visible session.
func AppendEventTx(ctx context.Context, tx *sql.Tx, in EventInput) (AppendedEvent, error) {
	if tx == nil {
		return AppendedEvent{}, errors.New("questionledgers: transaction required")
	}
	in.Kind = strings.TrimSpace(in.Kind)
	if in.Kind == "" {
		return AppendedEvent{}, errors.New("questionledgers: event kind is required")
	}
	if in.Round < 0 {
		return AppendedEvent{}, fmt.Errorf("questionledgers: invalid negative round %d", in.Round)
	}
	epoch, err := CurrentEpochTx(ctx, tx)
	if err != nil {
		return AppendedEvent{}, err
	}
	payload := strings.TrimSpace(in.PayloadJSON)
	if payload == "" {
		payload = "{}"
	}
	ts := in.CreatedAt.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	createdAt := timelayout.Format(ts)

	res, err := tx.ExecContext(ctx, `
		INSERT INTO event_log (
			epoch, kind, task_id, requirement_id, round, source_record_id,
			task_outcome, requirement_state, reason, payload_json,
			is_verification, audit_referenced, created_at
		) VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`,
		epoch, in.Kind, strings.TrimSpace(in.TaskID), strings.TrimSpace(in.RequirementID),
		in.Round, strings.TrimSpace(in.SourceRecordID),
		strings.TrimSpace(in.TaskOutcome), strings.TrimSpace(in.RequirementState), strings.TrimSpace(in.Reason),
		payload, boolInt(in.IsVerification), boolInt(in.AuditReferenced), createdAt,
	)
	if err != nil {
		return AppendedEvent{}, fmt.Errorf("insert event_log: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return AppendedEvent{}, fmt.Errorf("event_log rows affected: %w", err)
	}

	var globalSeq int64
	if err := tx.QueryRowContext(ctx, `
		SELECT global_seq FROM event_log
		WHERE epoch = ? AND kind = ? AND COALESCE(task_id, '') = ? AND round = ? AND source_record_id = ?`,
		epoch, in.Kind, strings.TrimSpace(in.TaskID), in.Round, strings.TrimSpace(in.SourceRecordID),
	).Scan(&globalSeq); err != nil {
		return AppendedEvent{}, fmt.Errorf("lookup event_log global_seq: %w", err)
	}

	sessionSeqs := make(map[string]int64, len(in.VisibleSessionIDs))
	seen := make(map[string]bool, len(in.VisibleSessionIDs))
	for _, rawSessionID := range in.VisibleSessionIDs {
		sessionID := strings.TrimSpace(rawSessionID)
		if sessionID == "" || seen[sessionID] {
			continue
		}
		seen[sessionID] = true
		seq, err := allocateSessionSeqTx(ctx, tx, sessionID, epoch, globalSeq)
		if err != nil {
			return AppendedEvent{}, err
		}
		sessionSeqs[sessionID] = seq
	}

	return AppendedEvent{
		GlobalSeq:   globalSeq,
		Epoch:       epoch,
		Inserted:    affected > 0,
		SessionSeqs: sessionSeqs,
	}, nil
}

func allocateSessionSeqTx(ctx context.Context, tx *sql.Tx, sessionID, epoch string, globalSeq int64) (int64, error) {
	var existing int64
	err := tx.QueryRowContext(ctx,
		`SELECT seq FROM event_log_session_seq WHERE session_id = ? AND global_seq = ?`,
		sessionID, globalSeq,
	).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("lookup event_log_session_seq: %w", err)
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO event_log_session_cursors (session_id, epoch, next_seq) VALUES (?, ?, 1)
		 ON CONFLICT(session_id, epoch) DO NOTHING`,
		sessionID, epoch,
	); err != nil {
		return 0, fmt.Errorf("init event_log_session_cursors: %w", err)
	}

	var seq int64
	if err := tx.QueryRowContext(ctx,
		`SELECT next_seq FROM event_log_session_cursors WHERE session_id = ? AND epoch = ?`,
		sessionID, epoch,
	).Scan(&seq); err != nil {
		return 0, fmt.Errorf("read event_log_session_cursors: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE event_log_session_cursors SET next_seq = ? WHERE session_id = ? AND epoch = ?`,
		seq+1, sessionID, epoch,
	); err != nil {
		return 0, fmt.Errorf("advance event_log_session_cursors: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO event_log_session_seq (session_id, epoch, seq, global_seq) VALUES (?, ?, ?, ?)`,
		sessionID, epoch, seq, globalSeq,
	); err != nil {
		return 0, fmt.Errorf("insert event_log_session_seq: %w", err)
	}
	return seq, nil
}

// SessionHighWaterSeqTx returns the highest events.seq allocated for sessionID
// in the current epoch (0 if no events have been recorded yet).
func SessionHighWaterSeqTx(ctx context.Context, tx *sql.Tx, sessionID string) (int64, string, error) {
	if tx == nil {
		return 0, "", errors.New("questionledgers: transaction required")
	}
	var epoch string
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM event_log_state WHERE singleton = 1`).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", err
	}
	var nextSeq int64
	err = tx.QueryRowContext(ctx,
		`SELECT next_seq FROM event_log_session_cursors WHERE session_id = ? AND epoch = ?`,
		strings.TrimSpace(sessionID), epoch,
	).Scan(&nextSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, epoch, nil
	}
	if err != nil {
		return 0, "", err
	}
	if nextSeq <= 1 {
		return 0, epoch, nil
	}
	return nextSeq - 1, epoch, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
