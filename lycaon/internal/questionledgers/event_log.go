// Package questionledgers owns the durable host ledgers for lifecycle events,
// worker decision transitions, and task event watermarks. Every ledger write
// runs inside the caller's committing transaction so a crash cannot separate a
// service fact from its ledger entry.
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

// ErrEventConflict reports an event whose key a session already used for other
// content.
var ErrEventConflict = errors.New("questionledgers: event key already holds other content")

// visibilityEpochNamespace is the fixed UUIDv5 namespace for deriving distinct
// opaque visible_epoch IDs per (ledger_epoch, session_id, basis_key).
var visibilityEpochNamespace = uuid.MustParse("6f4b3e5a-9c2d-4e7b-8a1f-3d5c7e9b2a4f")

// DeriveVisibilityEpoch returns the distinct opaque visible_epoch UUID for one
// (ledgerEpoch, sessionID, basisKey) tuple, compared only for equality.
func DeriveVisibilityEpoch(ledgerEpoch, sessionID, basisKey string) string {
	name := strings.TrimSpace(ledgerEpoch) + "\x00" + strings.TrimSpace(sessionID) + "\x00" + strings.TrimSpace(basisKey)
	return uuid.NewSHA1(visibilityEpochNamespace, []byte(name)).String()
}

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
	// SessionID is required only for AudienceOwnedSession kinds; ignored for
	// topology-derived kinds. A kind kept with its session belongs to it.
	SessionID string
	CreatedAt time.Time
}

// AppendedEvent reports the durable identity of an event written to event_log.
// GlobalSeq is the private internal occurrence identity; SessionSeqs reports
// the full-catalog basis seq allocated for each visible session.
type AppendedEvent struct {
	GlobalSeq   int64
	Epoch       string
	Inserted    bool
	SessionSeqs map[string]int64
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

// EnsureVisibilityBasisTx materializes the distinct opaque visible_epoch and
// gap-free visible sequence for (sessionID, ledgerEpoch, basisKey) inside tx,
// backfilling retained events in ledgerEpoch whose catalog permission kind is
// in basisKey and capturing task visible watermarks.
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

	visEpoch := DeriveVisibilityEpoch(ledgerEpoch, sessionID, basisKey)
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

// AppendEventTx validates in against EventCatalog, derives visible sessions
// from authoritative database topology, writes one event to event_log in tx
// under idempotency key (epoch, kind, COALESCE(task_id, ""), round,
// source_record_id), records its private audience in event_log_audience, and
// advances every materialized visibility basis for each visible session whose
// basis includes the event's catalog permission kind.
//
// A repeated idempotency key is immutable: it never re-inserts the event and
// never allocates a new session view. For a kind kept with its session the key
// is (session_id, kind, source_record_id), and a repeat that carries other
// content returns ErrEventConflict.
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

	fullBasis, _ := CanonicalBasis(nil)

	recorded, seen, err := recordedEventTx(ctx, tx, spec, epoch, in)
	if err != nil {
		return AppendedEvent{}, err
	}
	if seen {
		seqs, err := existingFullBasisSeqsTx(ctx, tx, epoch, fullBasis, recorded)
		if err != nil {
			return AppendedEvent{}, err
		}
		return AppendedEvent{
			GlobalSeq:   recorded,
			Epoch:       epoch,
			Inserted:    false,
			SessionSeqs: seqs,
		}, nil
	}

	visibleSessions, err := resolveEventAudienceTx(ctx, tx, spec, in)
	if err != nil {
		return AppendedEvent{}, err
	}
	if len(visibleSessions) == 0 {
		return AppendedEvent{}, fmt.Errorf("questionledgers: no authoritative audience for %s (task=%q session=%q)", in.Kind, in.TaskID, in.SessionID)
	}

	ts := in.CreatedAt.UTC()
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	createdAt := timelayout.Format(ts)

	owner := ""
	if spec.KeptWithSession {
		owner = in.SessionID
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO event_log (
			epoch, session_id, kind, task_id, requirement_id, round, source_record_id,
			task_outcome, requirement_state, reason, payload_json, created_at
		) VALUES (?, NULLIF(?, ''), ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, NULLIF(?, ''), NULLIF(?, ''), NULLIF(?, ''), ?, ?)`,
		epoch, owner, in.Kind, in.TaskID, in.RequirementID,
		in.Round, in.SourceRecordID,
		in.TaskOutcome, in.RequirementState, in.Reason,
		in.PayloadJSON, createdAt,
	)
	if err != nil {
		return AppendedEvent{}, fmt.Errorf("insert event_log: %w", err)
	}
	globalSeq, err := res.LastInsertId()
	if err != nil {
		return AppendedEvent{}, fmt.Errorf("event_log last insert id: %w", err)
	}

	allBases := CatalogPermissionBases()
	sessionSeqs := make(map[string]int64, len(visibleSessions))
	for _, sessionID := range visibleSessions {
		// Ensure every catalog-derived visibility basis exists before adding
		// the new audience row so each basis is stably numbered on first use
		// and survives SQL kind filters and restarts.
		for _, bk := range allBases {
			if _, err := EnsureVisibilityBasisTx(ctx, tx, sessionID, epoch, bk); err != nil {
				return AppendedEvent{}, err
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO event_log_audience (global_seq, session_id) VALUES (?, ?)`,
			globalSeq, sessionID,
		); err != nil {
			return AppendedEvent{}, fmt.Errorf("insert event_log_audience: %w", err)
		}

		// Advance every materialized visibility basis for (sessionID, epoch)
		// whose basis_key includes spec.PermissionKind.
		bases, err := listVisibilityBasesTx(ctx, tx, sessionID, epoch)
		if err != nil {
			return AppendedEvent{}, err
		}
		for _, b := range bases {
			if !basisContainsPermission(b.basisKey, spec.PermissionKind) {
				continue
			}
			seq, err := allocateVisibleSeqTx(ctx, tx, b.visibleEpoch, globalSeq)
			if err != nil {
				return AppendedEvent{}, err
			}
			if b.basisKey == fullBasis {
				sessionSeqs[sessionID] = seq
			}
		}
	}

	return AppendedEvent{
		GlobalSeq:   globalSeq,
		Epoch:       epoch,
		Inserted:    true,
		SessionSeqs: sessionSeqs,
	}, nil
}

// recordedEventTx finds the event already recorded under in's key.
func recordedEventTx(ctx context.Context, tx *sql.Tx, spec EventKindSpec, epoch string, in EventInput) (int64, bool, error) {
	var globalSeq int64
	same := true
	var err error
	if spec.KeptWithSession {
		err = tx.QueryRowContext(ctx, `
			SELECT global_seq,
			       COALESCE(task_id, '') = ? AND COALESCE(requirement_id, '') = ? AND round = ?
			       AND COALESCE(task_outcome, '') = ? AND COALESCE(requirement_state, '') = ?
			       AND COALESCE(reason, '') = ? AND payload_json = ?
			FROM event_log
			WHERE session_id = ? AND kind = ? AND source_record_id = ?`,
			in.TaskID, in.RequirementID, in.Round, in.TaskOutcome, in.RequirementState, in.Reason, in.PayloadJSON,
			in.SessionID, in.Kind, in.SourceRecordID,
		).Scan(&globalSeq, &same)
	} else {
		err = tx.QueryRowContext(ctx, `
			SELECT global_seq FROM event_log
			WHERE session_id IS NULL AND epoch = ? AND kind = ? AND COALESCE(task_id, '') = ? AND round = ? AND source_record_id = ?`,
			epoch, in.Kind, in.TaskID, in.Round, in.SourceRecordID,
		).Scan(&globalSeq)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("lookup recorded event: %w", err)
	}
	if !same {
		return 0, false, fmt.Errorf("%w: %s %s", ErrEventConflict, in.Kind, in.SourceRecordID)
	}
	return globalSeq, true, nil
}

// SessionEvent is one event kept with its session.
type SessionEvent struct {
	Kind        string
	TaskID      string
	PayloadJSON string
	CreatedAt   time.Time
}

// SessionEvents reads the events kept with sessionID in the order they were
// recorded. It returns every one of them, whatever a reader may see or a
// ledger epoch holds.
func SessionEvents(ctx context.Context, q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, sessionID string) ([]SessionEvent, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT kind, COALESCE(task_id, ''), payload_json, created_at
		FROM event_log
		WHERE session_id = ?
		ORDER BY global_seq`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("read session events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []SessionEvent
	for rows.Next() {
		var ev SessionEvent
		var at string
		if err := rows.Scan(&ev.Kind, &ev.TaskID, &ev.PayloadJSON, &at); err != nil {
			return nil, fmt.Errorf("read session event: %w", err)
		}
		if ev.CreatedAt, err = time.Parse(time.RFC3339Nano, at); err != nil {
			return nil, fmt.Errorf("read session event time: %w", err)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// SessionOfTaskEvent returns the session that keeps taskID's event of kind, or
// "" when there is no such event.
func SessionOfTaskEvent(ctx context.Context, q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}, kind, taskID string) (string, error) {
	var session string
	err := q.QueryRowContext(ctx, `
		SELECT session_id FROM event_log
		WHERE task_id = ? AND kind = ? AND session_id IS NOT NULL
		LIMIT 1`, taskID, kind).Scan(&session)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("find %s event: %w", kind, err)
	}
	return session, nil
}

// AttachScanAudienceTx binds a newly authorized session to an already-recorded
// terminal scan_finished event inside the scan-binding transaction. This keeps
// authorized late scan audience binding strictly separate from AppendEventTx's
// immutable replay deduplication.
//
// Returns (true, nil) when sessionID was newly attached to the scan's terminal
// event, or (false, nil) when the scan has no retained active-epoch
// scan_finished event or sessionID already holds audience for it. Refuses
// unauthorized sessions not present in session_scan_bindings.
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
		if _, err := allocateVisibleSeqTx(ctx, tx, b.visibleEpoch, globalSeq); err != nil {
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

func allocateVisibleSeqTx(ctx context.Context, tx *sql.Tx, visibleEpoch string, globalSeq int64) (int64, error) {
	var seq int64
	if err := tx.QueryRowContext(ctx,
		`SELECT next_seq FROM event_log_visibility_epochs WHERE visible_epoch = ?`,
		visibleEpoch,
	).Scan(&seq); err != nil {
		return 0, fmt.Errorf("read visibility epoch cursor: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE event_log_visibility_epochs SET next_seq = ? WHERE visible_epoch = ?`,
		seq+1, visibleEpoch,
	); err != nil {
		return 0, fmt.Errorf("advance visibility epoch cursor: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO event_log_visible_seq (visible_epoch, seq, global_seq) VALUES (?, ?, ?)`,
		visibleEpoch, seq, globalSeq,
	); err != nil {
		return 0, fmt.Errorf("insert event_log_visible_seq: %w", err)
	}
	return seq, nil
}

func existingFullBasisSeqsTx(ctx context.Context, tx *sql.Tx, ledgerEpoch, fullBasis string, globalSeq int64) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT ve.session_id, vs.seq
		FROM event_log_visible_seq vs
		JOIN event_log_visibility_epochs ve ON ve.visible_epoch = vs.visible_epoch
		WHERE ve.ledger_epoch = ? AND ve.basis_key = ? AND vs.global_seq = ?`,
		ledgerEpoch, fullBasis, globalSeq,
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
	if in.PayloadJSON = strings.TrimSpace(in.PayloadJSON); in.PayloadJSON == "" {
		in.PayloadJSON = "{}"
	}

	if in.SourceRecordID == "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s requires non-empty source_record_id", in.Kind)
	}
	if in.Round < 0 {
		return EventKindSpec{}, fmt.Errorf("questionledgers: invalid negative round %d", in.Round)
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
	if !spec.HasReason && in.Reason != "" {
		return EventKindSpec{}, fmt.Errorf("questionledgers: %s does not accept reason", in.Kind)
	}
	return spec, nil
}

func resolveEventAudienceTx(ctx context.Context, tx *sql.Tx, spec EventKindSpec, in EventInput) ([]string, error) {
	switch spec.Audience {
	case AudienceWorkerJob, AudienceWorkerCoordinator:
		return resolveWorkerJobAudienceTx(ctx, tx, in.TaskID, spec.Audience == AudienceWorkerJob)
	case AudienceScanSession:
		return resolveScanAudienceTx(ctx, tx, in.TaskID)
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
