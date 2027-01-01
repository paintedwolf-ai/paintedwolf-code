// Package questionledgers owns the durable host ledgers for lifecycle events,
// worker decision transitions, and task event watermarks. Every ledger write
// runs inside the caller's committing transaction so a crash cannot separate a
// service fact from its ledger entry.
package questionledgers

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/timelayout"
)

// EventInput describes one event. Its audience follows from eventCatalog and the
// stored owners, not from the caller.
type EventInput struct {
	SessionID        string
	PayloadJSON      string
	Kind             string
	TaskID           string
	RequirementID    string
	Round            int64
	SourceRecordID   string
	TaskOutcome      string
	RequirementState string
	CreatedAt        time.Time
}

// ActiveEpochTx returns the active opaque ledger epoch of event_log if
// initialized, or ("", false, nil) when no epoch has been minted yet.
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

// CurrentEpochTx returns the active opaque ledger epoch of event_log,
// initializing one if the store has not yet minted an epoch.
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

// EnsureVisibilityBasisTx creates the numbering of sessionID's view under
// basisKey, with the events and task bounds recorded so far.
func EnsureVisibilityBasisTx(ctx context.Context, tx *sql.Tx, sessionID, ledgerEpoch, basisKey string) (string, error) {
	if tx == nil {
		return "", errors.New("questionledgers: transaction required")
	}
	sessionID = strings.TrimSpace(sessionID)
	ledgerEpoch = strings.TrimSpace(ledgerEpoch)
	basisKey = strings.TrimSpace(basisKey)
	if sessionID == "" || ledgerEpoch == "" || basisKey == "" {
		return "", errors.New("questionledgers: session_id, ledger_epoch, and basis_key required")
	}

	var existing string
	err := tx.QueryRowContext(ctx, `
		SELECT visible_epoch FROM event_log_visibility_epochs
		WHERE session_id = ? AND ledger_epoch = ? AND basis_key = ?`,
		sessionID, ledgerEpoch, basisKey,
	).Scan(&existing)
	if err == nil && existing != "" {
		return existing, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("lookup visibility epoch: %w", err)
	}

	visEpoch := uuid.NewString()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO event_log_visibility_epochs (session_id, ledger_epoch, basis_key, visible_epoch, next_seq)
		VALUES (?, ?, ?, ?, 1)`,
		sessionID, ledgerEpoch, basisKey, visEpoch,
	); err != nil {
		return "", fmt.Errorf("insert visibility epoch: %w", err)
	}

	// Backfill retained events in ledgerEpoch that belong to sessionID and basisKey.
	seqs, err := retainedEventsOfBasisTx(ctx, tx, sessionID, ledgerEpoch, basisKey)
	if err != nil {
		return "", err
	}

	var nextSeq int64 = 1
	for _, gseq := range seqs {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO event_log_visible_seq (visible_epoch, seq, global_seq) VALUES (?, ?, ?)`,
			visEpoch, nextSeq, gseq,
		); err != nil {
			return "", fmt.Errorf("backfill event_log_visible_seq: %w", err)
		}
		nextSeq++
	}
	if nextSeq > 1 {
		if _, err := tx.ExecContext(ctx,
			`UPDATE event_log_visibility_epochs SET next_seq = ? WHERE visible_epoch = ?`,
			nextSeq, visEpoch,
		); err != nil {
			return "", fmt.Errorf("update visibility epoch cursor: %w", err)
		}
	}

	// Backfill task visible watermarks from durable task_event_watermarks.
	if err := backfillTaskVisibleWatermarksTx(ctx, tx, sessionID, ledgerEpoch, visEpoch); err != nil {
		return "", err
	}
	return visEpoch, nil
}

// retainedEventsOfBasisTx returns the events of ledgerEpoch that sessionID may
// see under basisKey, oldest first.
func retainedEventsOfBasisTx(ctx context.Context, tx *sql.Tx, sessionID, ledgerEpoch, basisKey string) (seqs []int64, err error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.global_seq, e.kind
		FROM event_log_audience a
		JOIN event_log e ON e.global_seq = a.global_seq
		WHERE a.session_id = ? AND e.epoch = ?
		ORDER BY e.global_seq ASC`,
		sessionID, ledgerEpoch,
	)
	if err != nil {
		return nil, fmt.Errorf("backfill visibility epoch query: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	for rows.Next() {
		var gseq int64
		var kind string
		if err := rows.Scan(&gseq, &kind); err != nil {
			return nil, err
		}
		spec, ok := LookupEventKind(kind)
		if !ok {
			return nil, fmt.Errorf("questionledgers: unknown stored event kind %q", kind)
		}
		if basisContainsPermission(basisKey, spec.PermissionKind) {
			seqs = append(seqs, gseq)
		}
	}
	return seqs, rows.Err()
}

// LookupVisibilityBasisTx checks whether (sessionID, ledgerEpoch, basisKey)
// has a materialized visible_epoch.
func LookupVisibilityBasisTx(ctx context.Context, tx *sql.Tx, sessionID, ledgerEpoch, basisKey string) (string, bool, error) {
	if tx == nil {
		return "", false, errors.New("questionledgers: transaction required")
	}
	var visEpoch string
	err := tx.QueryRowContext(ctx, `
		SELECT visible_epoch FROM event_log_visibility_epochs
		WHERE session_id = ? AND ledger_epoch = ? AND basis_key = ?`,
		strings.TrimSpace(sessionID), strings.TrimSpace(ledgerEpoch), strings.TrimSpace(basisKey),
	).Scan(&visEpoch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return visEpoch, visEpoch != "", nil
}

// VisibleBoundsTx returns the first number that a view still holds and the last
// one it gave. The first is one past the last when the view holds no event.
func VisibleBoundsTx(ctx context.Context, tx *sql.Tx, visibleEpoch string) (oldest, latest int64, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT COALESCE((SELECT MIN(seq) FROM event_log_visible_seq WHERE visible_epoch = v.visible_epoch), v.next_seq), v.next_seq - 1
		FROM event_log_visibility_epochs v WHERE v.visible_epoch = ?`,
		visibleEpoch,
	).Scan(&oldest, &latest)
	if err != nil {
		return 0, 0, fmt.Errorf("read event bounds: %w", err)
	}
	return oldest, latest, nil
}

// AppendEventTx records one event in tx and numbers it in the views of every
// session that may see it. Recording the same event again changes nothing, not
// even its audience.
func AppendEventTx(ctx context.Context, tx *sql.Tx, in EventInput) error {
	_, err := AppendNewEventTx(ctx, tx, in)
	return err
}

// AppendNewEventTx is AppendEventTx for a caller that acts on an event once: it
// reports whether the event was not recorded before.
func AppendNewEventTx(ctx context.Context, tx *sql.Tx, in EventInput) (bool, error) {
	if tx == nil {
		return false, errors.New("questionledgers: transaction required")
	}
	spec, err := validateEventInput(&in)
	if err != nil {
		return false, err
	}
	epoch, err := CurrentEpochTx(ctx, tx)
	if err != nil {
		return false, err
	}

	var recorded int64
	if spec.Audience == AudienceOwnedSession {
		err = tx.QueryRowContext(ctx, `SELECT global_seq FROM event_log
			WHERE session_id = ? AND kind = ? AND source_record_id = ?`,
			in.SessionID, in.Kind, in.SourceRecordID).Scan(&recorded)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT global_seq FROM event_log
			WHERE session_id IS NULL AND epoch = ? AND kind = ? AND COALESCE(task_id, '') = ? AND round = ? AND source_record_id = ?`,
			epoch, in.Kind, in.TaskID, in.Round, in.SourceRecordID).Scan(&recorded)
	}
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("look up a recorded event: %w", err)
	}

	visibleSessions, err := resolveEventAudienceTx(ctx, tx, spec, in)
	if err != nil {
		return false, err
	}
	if len(visibleSessions) == 0 {
		return false, fmt.Errorf("questionledgers: no authoritative audience for %s (task=%q)", in.Kind, in.TaskID)
	}

	ts := in.CreatedAt.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	createdAt := timelayout.Format(ts)

	res, err := tx.ExecContext(ctx, `
		INSERT INTO event_log (
			epoch, kind, task_id, requirement_id, round, source_record_id,
			task_outcome, requirement_state, created_at, session_id, payload_json
		) VALUES (?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''))`,
		epoch, in.Kind, in.TaskID, in.RequirementID,
		in.Round, in.SourceRecordID,
		in.TaskOutcome, in.RequirementState,
		createdAt, in.SessionID, in.PayloadJSON,
	)
	if err != nil {
		return false, fmt.Errorf("insert event_log: %w", err)
	}
	globalSeq, err := res.LastInsertId()
	if err != nil {
		return false, fmt.Errorf("event_log last insert id: %w", err)
	}

	allBases := CatalogPermissionBases()
	for _, sessionID := range visibleSessions {
		// Ensure every catalog-derived visibility basis exists before adding
		// the new audience row so each basis is stably numbered on first use
		// and survives SQL kind filters and restarts.
		for _, bk := range allBases {
			if _, err := EnsureVisibilityBasisTx(ctx, tx, sessionID, epoch, bk); err != nil {
				return false, err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO event_log_audience (global_seq, session_id) VALUES (?, ?)`,
			globalSeq, sessionID,
		); err != nil {
			return false, fmt.Errorf("insert event_log_audience: %w", err)
		}

		// Advance every materialized visibility basis for (sessionID, epoch)
		// whose basis_key includes spec.PermissionKind.
		bases, err := listVisibilityBasesTx(ctx, tx, sessionID, epoch)
		if err != nil {
			return false, err
		}
		for _, b := range bases {
			if !basisContainsPermission(b.basisKey, spec.PermissionKind) {
				continue
			}
			if err := allocateVisibleSeqTx(ctx, tx, b.visibleEpoch, globalSeq); err != nil {
				return false, err
			}
		}
	}

	return true, nil
}

// AttachScanAudienceTx shows the recorded completion of a scan to a session that
// joined the scan later, and reports whether it was newly shown. It refuses a
// session without a binding to the scan.
func AttachScanAudienceTx(ctx context.Context, tx *sql.Tx, scanID, sessionID string) (bool, error) {
	if tx == nil {
		return false, errors.New("questionledgers: transaction required")
	}
	scanID = strings.TrimSpace(scanID)
	sessionID = strings.TrimSpace(sessionID)
	if scanID == "" || sessionID == "" {
		return false, errors.New("questionledgers: scan_id and session_id required")
	}
	var bound int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM session_scan_bindings WHERE scan_id = ? AND session_id = ?`,
		scanID, sessionID,
	).Scan(&bound); err != nil {
		return false, fmt.Errorf("verify scan binding for %s/%s: %w", scanID, sessionID, err)
	}
	if bound == 0 {
		return false, fmt.Errorf("questionledgers: session %q is not bound to scan %q", sessionID, scanID)
	}
	epoch, ok, err := ActiveEpochTx(ctx, tx)
	if err != nil || !ok {
		return false, err
	}
	var globalSeq int64
	err = tx.QueryRowContext(ctx, `
		SELECT global_seq FROM event_log
		WHERE epoch = ? AND kind = 'scan_finished' AND task_id = ?
		ORDER BY global_seq DESC LIMIT 1`,
		epoch, scanID,
	).Scan(&globalSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lookup scan_finished event for %s: %w", scanID, err)
	}
	var already int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM event_log_audience WHERE global_seq = ? AND session_id = ?`,
		globalSeq, sessionID,
	).Scan(&already); err != nil {
		return false, err
	}
	if already > 0 {
		return false, nil
	}

	spec, _ := LookupEventKind("scan_finished")
	for _, bk := range CatalogPermissionBases() {
		if _, err := EnsureVisibilityBasisTx(ctx, tx, sessionID, epoch, bk); err != nil {
			return false, err
		}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO event_log_audience (global_seq, session_id) VALUES (?, ?)`,
		globalSeq, sessionID,
	); err != nil {
		return false, fmt.Errorf("attach scan audience: %w", err)
	}
	bases, err := listVisibilityBasesTx(ctx, tx, sessionID, epoch)
	if err != nil {
		return false, err
	}
	for _, b := range bases {
		if !basisContainsPermission(b.basisKey, spec.PermissionKind) {
			continue
		}
		if err := allocateVisibleSeqTx(ctx, tx, b.visibleEpoch, globalSeq); err != nil {
			return false, err
		}
	}
	return true, nil
}

type visibilityBasisRow struct {
	basisKey     string
	visibleEpoch string
}

func listVisibilityBasesTx(ctx context.Context, tx *sql.Tx, sessionID, ledgerEpoch string) ([]visibilityBasisRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT basis_key, visible_epoch FROM event_log_visibility_epochs
		WHERE session_id = ? AND ledger_epoch = ?`,
		sessionID, ledgerEpoch,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []visibilityBasisRow
	for rows.Next() {
		var r visibilityBasisRow
		if err := rows.Scan(&r.basisKey, &r.visibleEpoch); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func allocateVisibleSeqTx(ctx context.Context, tx *sql.Tx, visibleEpoch string, globalSeq int64) error {
	var seq int64
	if err := tx.QueryRowContext(ctx,
		`SELECT next_seq FROM event_log_visibility_epochs WHERE visible_epoch = ?`,
		visibleEpoch,
	).Scan(&seq); err != nil {
		return fmt.Errorf("read visibility epoch cursor: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE event_log_visibility_epochs SET next_seq = ? WHERE visible_epoch = ?`,
		seq+1, visibleEpoch,
	); err != nil {
		return fmt.Errorf("advance visibility epoch cursor: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO event_log_visible_seq (visible_epoch, seq, global_seq) VALUES (?, ?, ?)`,
		visibleEpoch, seq, globalSeq,
	); err != nil {
		return fmt.Errorf("insert event_log_visible_seq: %w", err)
	}
	return nil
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

	if in.SourceRecordID == "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s requires non-empty source_record_id", in.Kind)
	}
	if in.Round < 0 {
		return EventKindSpec{}, fmt.Errorf("questionledgers: invalid negative round %d", in.Round)
	}
	if spec.Audience == AudienceOwnedSession {
		if in.SessionID == "" || !json.Valid([]byte(in.PayloadJSON)) {
			return EventKindSpec{}, fmt.Errorf("questionledgers: %s requires a session and payload", in.Kind)
		}
	} else if in.SessionID != "" || in.PayloadJSON != "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s does not take a session payload", in.Kind)
	}
	if spec.HasTaskID && !spec.TaskIDOptional && in.TaskID == "" {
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
	return spec, nil
}

func resolveEventAudienceTx(ctx context.Context, tx *sql.Tx, spec EventKindSpec, in EventInput) ([]string, error) {
	switch spec.Audience {
	case AudienceOwnedSession:
		return []string{in.SessionID}, nil
	case AudienceWorkerJob, AudienceWorkerCoordinator:
		return resolveWorkerJobAudienceTx(ctx, tx, in.TaskID, spec.Audience == AudienceWorkerJob)
	case AudienceScanSession:
		return resolveScanAudienceTx(ctx, tx, in.TaskID)
	default:
		return nil, fmt.Errorf("questionledgers: unsupported audience %q", spec.Audience)
	}
}

func resolveWorkerJobAudienceTx(ctx context.Context, tx *sql.Tx, jobID string, includeChild bool) ([]string, error) {
	var parentID, childID string
	err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(parent_session_id, ''), COALESCE(child_session_id, '')
		FROM worker_jobs WHERE id = ?`, jobID,
	).Scan(&parentID, &childID)
	if err != nil {
		return nil, fmt.Errorf("resolve worker job %s audience: %w", jobID, err)
	}
	var out []string
	if p := strings.TrimSpace(parentID); p != "" {
		out = append(out, p)
	}
	if includeChild {
		if c := strings.TrimSpace(childID); c != "" && c != strings.TrimSpace(parentID) {
			out = append(out, c)
		}
	}
	return out, nil
}

func resolveScanAudienceTx(ctx context.Context, tx *sql.Tx, scanID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT session_id FROM session_scan_bindings
		WHERE scan_id = ? ORDER BY session_id ASC`, scanID,
	)
	if err != nil {
		return nil, fmt.Errorf("resolve scan %s audience: %w", scanID, err)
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
}
