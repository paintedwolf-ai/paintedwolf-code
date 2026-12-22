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
// committing transaction. Audience is derived authoritatively from database
// topology according to EventCatalog, never from an arbitrary caller list.
type EventInput struct {
	Kind             string
	TaskID           string
	RequirementID    string
	Round            int64
	SourceRecordID   string
	TaskOutcome      string
	RequirementState string
	Reason           string
	PayloadJSON      string
	AuditReferenced  bool
	// SessionID is required only for AudienceOwnedSession kinds (gates,
	// verification, objectives); ignored for topology-derived kinds.
	SessionID string
	CreatedAt time.Time
}

// AppendedEvent reports the durable identity of an event written to event_log.
type AppendedEvent struct {
	GlobalSeq   int64
	Epoch       string
	Inserted    bool
	SessionSeqs map[string]int64
}

// ActiveEpochTx returns the active opaque epoch of event_log if initialized,
// or ("", false, nil) when no epoch has been minted yet.
func ActiveEpochTx(ctx context.Context, tx *sql.Tx) (string, bool, error) {
	if tx == nil {
		return "", false, errors.New("questionledgers: transaction required")
	}
	var epoch string
	err := tx.QueryRowContext(ctx, `SELECT epoch FROM event_log_state WHERE singleton = 1`).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read event_log epoch: %w", err)
	}
	return epoch, epoch != "", nil
}

// CurrentEpochTx returns the active opaque epoch of event_log, initializing
// one if the store has not yet minted an epoch.
func CurrentEpochTx(ctx context.Context, tx *sql.Tx) (string, error) {
	if epoch, ok, err := ActiveEpochTx(ctx, tx); err != nil {
		return "", err
	} else if ok {
		return epoch, nil
	}
	epoch := uuid.NewString()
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

// AppendEventTx validates in against EventCatalog, derives visible sessions
// from authoritative database topology, writes one event to event_log in tx
// under idempotency key (epoch, kind, COALESCE(task_id, ''), round,
// source_record_id), and allocates per-session gap-free seq values.
//
// A repeated idempotency key (even after the original row was pruned by
// retention) is immutable: it never re-inserts the event and never allocates a
// new session view.
func AppendEventTx(ctx context.Context, tx *sql.Tx, in EventInput) (AppendedEvent, error) {
	if tx == nil {
		return AppendedEvent{}, errors.New("questionledgers: transaction required")
	}
	spec, err := validateEventInput(&in)
	if err != nil {
		return AppendedEvent{}, err
	}
	epoch, err := CurrentEpochTx(ctx, tx)
	if err != nil {
		return AppendedEvent{}, err
	}

	// Check durable idempotency table first so retries after pruning remain
	// immutable and never widen visibility or re-allocate seq values.
	var seenGlobalSeq int64
	err = tx.QueryRowContext(ctx, `
		SELECT global_seq FROM event_log_seen
		WHERE epoch = ? AND kind = ? AND task_id_key = ? AND round = ? AND source_record_id = ?`,
		epoch, in.Kind, in.TaskID, in.Round, in.SourceRecordID,
	).Scan(&seenGlobalSeq)
	if err == nil {
		seqs, err := existingSessionSeqsTx(ctx, tx, seenGlobalSeq)
		if err != nil {
			return AppendedEvent{}, err
		}
		return AppendedEvent{
			GlobalSeq:   seenGlobalSeq,
			Epoch:       epoch,
			Inserted:    false,
			SessionSeqs: seqs,
		}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return AppendedEvent{}, fmt.Errorf("lookup event_log_seen: %w", err)
	}

	visibleSessions, err := resolveEventAudienceTx(ctx, tx, spec, in)
	if err != nil {
		return AppendedEvent{}, err
	}
	if len(visibleSessions) == 0 {
		return AppendedEvent{}, fmt.Errorf("questionledgers: no authoritative audience for %s (task=%q session=%q)", in.Kind, in.TaskID, in.SessionID)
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
		) VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?)`,
		epoch, in.Kind, in.TaskID, in.RequirementID,
		in.Round, in.SourceRecordID,
		in.TaskOutcome, in.RequirementState, in.Reason,
		payload, boolInt(spec.IsVerification), boolInt(in.AuditReferenced), createdAt,
	)
	if err != nil {
		return AppendedEvent{}, fmt.Errorf("insert event_log: %w", err)
	}
	globalSeq, err := res.LastInsertId()
	if err != nil {
		return AppendedEvent{}, fmt.Errorf("event_log last insert id: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO event_log_seen (epoch, kind, task_id_key, round, source_record_id, global_seq)
		VALUES (?, ?, ?, ?, ?, ?)`,
		epoch, in.Kind, in.TaskID, in.Round, in.SourceRecordID, globalSeq,
	); err != nil {
		return AppendedEvent{}, fmt.Errorf("insert event_log_seen: %w", err)
	}

	sessionSeqs := make(map[string]int64, len(visibleSessions))
	for _, sessionID := range visibleSessions {
		seq, err := allocateSessionSeqTx(ctx, tx, sessionID, epoch, globalSeq)
		if err != nil {
			return AppendedEvent{}, err
		}
		sessionSeqs[sessionID] = seq
	}

	return AppendedEvent{
		GlobalSeq:   globalSeq,
		Epoch:       epoch,
		Inserted:    true,
		SessionSeqs: sessionSeqs,
	}, nil
}

func validateEventInput(in *EventInput) (EventKindSpec, error) {
	in.Kind = strings.TrimSpace(in.Kind)
	spec, ok := LookupEventKind(in.Kind)
	if !ok {
		return EventKindSpec{}, fmt.Errorf("questionledgers: unknown event kind %q", in.Kind)
	}
	in.TaskID = strings.TrimSpace(in.TaskID)
	in.RequirementID = strings.TrimSpace(in.RequirementID)
	in.SourceRecordID = strings.TrimSpace(in.SourceRecordID)
	in.TaskOutcome = strings.TrimSpace(in.TaskOutcome)
	in.RequirementState = strings.TrimSpace(in.RequirementState)
	in.Reason = strings.TrimSpace(in.Reason)
	in.SessionID = strings.TrimSpace(in.SessionID)

	if in.SourceRecordID == "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s requires non-empty source_record_id", in.Kind)
	}
	if in.Round < 0 {
		return EventKindSpec{}, fmt.Errorf("questionledgers: invalid negative round %d", in.Round)
	}
	if spec.HasTaskID && in.TaskID == "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s requires task_id", in.Kind)
	}
	if !spec.HasTaskID && in.TaskID != "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s does not accept task_id", in.Kind)
	}
	if spec.HasRequirementID && in.RequirementID == "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s requires requirement_id", in.Kind)
	}
	if !spec.HasRequirementID && in.RequirementID != "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s does not accept requirement_id", in.Kind)
	}
	if spec.HasTaskOutcome {
		if !ValidTaskOutcome(in.TaskOutcome) {
			return EventKindSpec{}, fmt.Errorf("questionledgers: %s invalid task_outcome %q", in.Kind, in.TaskOutcome)
		}
	} else if in.TaskOutcome != "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s does not accept task_outcome", in.Kind)
	}
	if spec.HasRequirementState {
		if !ValidRequirementState(in.RequirementState) {
			return EventKindSpec{}, fmt.Errorf("questionledgers: %s invalid requirement_state %q", in.Kind, in.RequirementState)
		}
	} else if in.RequirementState != "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s does not accept requirement_state", in.Kind)
	}
	if !spec.HasReason && in.Reason != "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s does not accept reason", in.Kind)
	}
	return spec, nil
}

func resolveEventAudienceTx(ctx context.Context, tx *sql.Tx, spec EventKindSpec, in EventInput) ([]string, error) {
	switch spec.Audience {
	case AudienceWorkerJob, AudienceWorkerCoordinator:
		var parentID, childID string
		err := tx.QueryRowContext(ctx, `
			SELECT COALESCE(parent_session_id, ''), COALESCE(child_session_id, '')
			FROM worker_jobs WHERE id = ?`, in.TaskID,
		).Scan(&parentID, &childID)
		if err != nil {
			return nil, fmt.Errorf("resolve worker job %s audience: %w", in.TaskID, err)
		}
		var out []string
		if p := strings.TrimSpace(parentID); p != "" {
			out = append(out, p)
		}
		if spec.Audience == AudienceWorkerJob {
			if c := strings.TrimSpace(childID); c != "" && c != strings.TrimSpace(parentID) {
				out = append(out, c)
			}
		}
		return out, nil

	case AudienceScanSession:
		rows, err := tx.QueryContext(ctx, `
			SELECT DISTINCT session_id FROM session_scan_bindings
			WHERE scan_id = ? ORDER BY session_id ASC`, in.TaskID,
		)
		if err != nil {
			return nil, fmt.Errorf("resolve scan %s audience: %w", in.TaskID, err)
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var sid string
			if err := rows.Scan(&sid); err != nil {
				return nil, err
			}
			if sid = strings.TrimSpace(sid); sid != "" {
				out = append(out, sid)
			}
		}
		return out, rows.Err()

	case AudienceOwnedSession:
		if in.SessionID == "" {
			return nil, fmt.Errorf("questionledgers: %s requires session_id", in.Kind)
		}
		var exists int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, in.SessionID).Scan(&exists); err != nil {
			return nil, err
		}
		if exists != 1 {
			return nil, fmt.Errorf("questionledgers: unknown session %q", in.SessionID)
		}
		return []string{in.SessionID}, nil

	default:
		return nil, fmt.Errorf("questionledgers: unsupported audience %q", spec.Audience)
	}
}

func existingSessionSeqsTx(ctx context.Context, tx *sql.Tx, globalSeq int64) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT session_id, seq FROM event_log_session_seq WHERE global_seq = ?`,
		globalSeq,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int64{}
	for rows.Next() {
		var sid string
		var seq int64
		if err := rows.Scan(&sid, &seq); err != nil {
			return nil, err
		}
		out[sid] = seq
	}
	return out, rows.Err()
}

func allocateSessionSeqTx(ctx context.Context, tx *sql.Tx, sessionID, epoch string, globalSeq int64) (int64, error) {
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
// in the current epoch (0 if no events have been recorded yet in this epoch).
func SessionHighWaterSeqTx(ctx context.Context, tx *sql.Tx, sessionID string) (int64, string, error) {
	epoch, ok, err := ActiveEpochTx(ctx, tx)
	if err != nil || !ok {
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
