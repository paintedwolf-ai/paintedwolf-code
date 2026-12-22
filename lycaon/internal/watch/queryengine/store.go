package queryengine

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sqlshape"
)

// DurableStore persists query subscription state, persistable retrieval
// handles, and presentation reservations in SQLite using single-transaction
// owner operations so a fresh Engine recovers cleanly across restarts.
type DurableStore interface {
	// RegisterAtomic reads the watermark (inside tx so retention cannot interleave),
	// applies it to sub via applyWM, and inserts the subscription + initial pin
	// in ONE atomic transaction.
	RegisterAtomic(ctx context.Context, sub *Subscription, applyWM func(tx *sql.Tx) error) error
	// CommitEvaluationAtomic persists updated cursor, baseline, pin count,
	// presentation reservation, and optional retrieval handle in ONE transaction.
	CommitEvaluationAtomic(ctx context.Context, sub *Subscription, retrieval *RetrievalEntry) error
	// CommitPresentation records that presentationID was acknowledged by delivery.
	CommitPresentation(ctx context.Context, watchID, presentationID string) error
	// CancelAtomic marks watchID terminal, zeroes pins, and consumes its retrievals
	// in ONE transaction so restart cannot reactivate a canceled or revoked watch.
	CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error
	// DeleteSubscription removes a registration on failed registration rollback.
	DeleteSubscription(ctx context.Context, watchID string) error
	// ConsumeRetrievalAtomic marks handle consumed and updates watchID's pinned_count
	// in ONE transaction before disclosing retained rows.
	ConsumeRetrievalAtomic(ctx context.Context, handle, watchID string, newPinnedCount int) error
	// LoadActive loads all non-terminal subscriptions and unconsumed retrievals,
	// failing closed on any malformed durable JSON.
	LoadActive(ctx context.Context) ([]*Subscription, []*RetrievalEntry, error)
	// DrainWakeWork reads and deletes durable wake-work rows atomically.
	DrainWakeWork(ctx context.Context, limit int) ([]db.WakeWorkRow, error)
}

// SQLStore is the SQLite implementation of DurableStore backed by the host DB.
type SQLStore struct {
	db *sql.DB
}

// NewSQLStore wraps an existing *sql.DB containing watch_query_subscriptions,
// watch_query_retrievals, and watch_wake_work.
func NewSQLStore(database *sql.DB) *SQLStore {
	return &SQLStore{db: database}
}

type persistedPositionEntry struct {
	Store    string `json:"store"`
	Table    string `json:"table,omitempty"`
	Revision int64  `json:"revision"`
}

type persistedKeyedEntry struct {
	RowHash   string                `json:"row_hash"`
	KeyValues []sqlshape.ParamValue `json:"key_values,omitempty"`
}

func (s *SQLStore) RegisterAtomic(ctx context.Context, sub *Subscription, applyWM func(tx *sql.Tx) error) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if applyWM != nil {
		if err := applyWM(tx); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	if err := upsertSubscriptionTx(ctx, tx, sub); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) CommitEvaluationAtomic(ctx context.Context, sub *Subscription, retrieval *RetrievalEntry) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := upsertSubscriptionTx(ctx, tx, sub); err != nil {
		_ = tx.Rollback()
		return err
	}
	if retrieval != nil {
		if err := upsertRetrievalTx(ctx, tx, retrieval); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLStore) CommitPresentation(ctx context.Context, watchID, presentationID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := s.db.ExecContext(ctx, `
UPDATE watch_query_subscriptions
SET presentation_committed_id = ?1, updated_at = ?2
WHERE watch_id = ?3`, presentationID, now, watchID)
	return err
}

func (s *SQLStore) CancelAtomic(ctx context.Context, watchID string, reason TerminalReason) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_subscriptions
SET state = 'terminal', terminal_reason = ?1, pinned_count = 0, updated_at = ?2
WHERE watch_id = ?3`, string(reason), now, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_retrievals
SET consumed = 1, pinned_count = 0
WHERE watch_id = ?1 AND consumed = 0`, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *SQLStore) DeleteSubscription(ctx context.Context, watchID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM watch_query_subscriptions WHERE watch_id = ?`, watchID)
	return err
}

func (s *SQLStore) ConsumeRetrievalAtomic(ctx context.Context, handle, watchID string, newPinnedCount int) error {
	if s == nil || s.db == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_retrievals
SET consumed = 1, pinned_count = 0
WHERE handle = ?1`, handle); err != nil {
		_ = tx.Rollback()
		return err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := tx.ExecContext(ctx, `
UPDATE watch_query_subscriptions
SET pinned_count = ?1, updated_at = ?2
WHERE watch_id = ?3`, newPinnedCount, now, watchID); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func upsertSubscriptionTx(ctx context.Context, tx *sql.Tx, sub *Subscription) error {
	paramsJSON, err := json.Marshal(sub.Request.Params)
	if err != nil {
		return err
	}
	attachedJSON, err := json.Marshal(sub.Request.Attached)
	if err != nil {
		return err
	}
	onJSON, err := json.Marshal(sub.Request.On)
	if err != nil {
		return err
	}
	keysJSON, err := json.Marshal(sub.Request.Keys)
	if err != nil {
		return err
	}
	posList := make([]persistedPositionEntry, 0, len(sub.Position.Entries))
	for k, rev := range sub.Position.Entries {
		posList = append(posList, persistedPositionEntry{Store: k.Store, Table: k.Table, Revision: rev})
	}
	posJSON, err := json.Marshal(posList)
	if err != nil {
		return err
	}
	msMap := make(map[string]int, len(sub.Multiset))
	for h, c := range sub.Multiset {
		msMap[hex.EncodeToString(h[:])] = c
	}
	msJSON, err := json.Marshal(msMap)
	if err != nil {
		return err
	}
	keyedMap := make(map[string]persistedKeyedEntry, len(sub.Keyed))
	for kh, ke := range sub.Keyed {
		keyedMap[hex.EncodeToString(kh[:])] = persistedKeyedEntry{
			RowHash:   hex.EncodeToString(ke.RowHash[:]),
			KeyValues: ke.KeyValues,
		}
	}
	keyedJSON, err := json.Marshal(keyedMap)
	if err != nil {
		return err
	}
	pending := make([]Row, len(sub.PendingOccRows))
	for i, r := range sub.PendingOccRows {
		if r.Persistable {
			pending[i] = r
		} else {
			pending[i] = Row{
				OccurrenceEpoch: r.OccurrenceEpoch,
				OccurrenceSeq:   r.OccurrenceSeq,
				DueInstant:      r.DueInstant,
				Persistable:     false,
			}
		}
	}
	pendingJSON, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	countsJSON, err := json.Marshal(sub.Counts)
	if err != nil {
		return err
	}
	expiresAt := ""
	if !sub.ExpiresAt.IsZero() {
		expiresAt = sub.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	normalized := sub.Request.SQL
	if sub.Analysis != nil && sub.Analysis.NormalizedSQL != "" {
		normalized = sub.Analysis.NormalizedSQL
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)

	_, err = tx.ExecContext(ctx, `
INSERT INTO watch_query_subscriptions (
    watch_id, handle, invocation_id, schedule_class,
    project_id, session_id, owner_id, role, visibility_fingerprint, workspace_id, baseline_id, catalog_version,
    sql_text, normalized_sql, mode, params_json, attached_json, on_json, keys_json, since,
    repeat, expires_at, standing, state, terminal_reason,
    position_json, complete, armed, multiset_json, keyed_json, result_digest,
    occurrence_epoch, examined_through, delivered_through, pending_occ_json,
    consecutive_sql_failures, contention_retry_idx, anchor_time, last_eval_id, last_boot_id,
    pinned_count, retention_counts_json, presentation_reserved_id, presentation_committed_id, updated_at
) VALUES (
    ?1, ?2, ?3, ?4,
    ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12,
    ?13, ?14, ?15, ?16, ?17, ?18, ?19, ?20,
    ?21, ?22, ?23, ?24, ?25,
    ?26, ?27, ?28, ?29, ?30, ?31,
    ?32, ?33, ?34, ?35,
    ?36, ?37, ?38, ?39, ?40,
    ?41, ?42, ?43, ?44, ?45
)
ON CONFLICT(watch_id) DO UPDATE SET
    visibility_fingerprint = excluded.visibility_fingerprint,
    catalog_version = excluded.catalog_version,
    state = excluded.state,
    terminal_reason = excluded.terminal_reason,
    position_json = excluded.position_json,
    complete = excluded.complete,
    armed = excluded.armed,
    multiset_json = excluded.multiset_json,
    keyed_json = excluded.keyed_json,
    result_digest = excluded.result_digest,
    occurrence_epoch = excluded.occurrence_epoch,
    examined_through = excluded.examined_through,
    delivered_through = excluded.delivered_through,
    pending_occ_json = excluded.pending_occ_json,
    consecutive_sql_failures = excluded.consecutive_sql_failures,
    contention_retry_idx = excluded.contention_retry_idx,
    anchor_time = excluded.anchor_time,
    last_eval_id = excluded.last_eval_id,
    last_boot_id = excluded.last_boot_id,
    pinned_count = excluded.pinned_count,
    retention_counts_json = excluded.retention_counts_json,
    presentation_reserved_id = excluded.presentation_reserved_id,
    presentation_committed_id = excluded.presentation_committed_id,
    updated_at = excluded.updated_at`,
		sub.WatchID, sub.Handle, sub.InvocationID, string(sub.Class),
		sub.Route.ProjectID, sub.Route.SessionID, sub.Route.OwnerID, sub.Route.Role, sub.Route.VisibilityFingerprint, sub.Route.WorkspaceID, sub.Route.BaselineID, sub.CatalogVersion,
		sub.Request.SQL, normalized, string(sub.Request.Mode), string(paramsJSON), string(attachedJSON), string(onJSON), string(keysJSON), string(sub.Request.Since),
		boolToInt(sub.Repeat), expiresAt, boolToInt(sub.Standing), string(sub.State), string(sub.Terminal),
		string(posJSON), boolToInt(sub.Complete), boolToInt(sub.Armed), string(msJSON), string(keyedJSON), hex.EncodeToString(sub.ResultDigest[:]),
		sub.OccurrenceEpoch, sub.ExaminedThrough, sub.DeliveredThrough, string(pendingJSON),
		sub.ConsecutiveSQLFailures, sub.ContentionRetryIdx, sub.AnchorTime.UTC().Format(time.RFC3339Nano), sub.LastEvalID, sub.LastBootID,
		sub.PinnedCount, string(countsJSON), sub.PresentationReservedID, sub.PresentationCommittedID, now,
	)
	return err
}

func upsertRetrievalTx(ctx context.Context, tx *sql.Tx, entry *RetrievalEntry) error {
	rowsJSON := "[]"
	if entry.Persistable && len(entry.Rows) > 0 {
		b, err := json.Marshal(entry.Rows)
		if err != nil {
			return err
		}
		rowsJSON = string(b)
	}
	_, err := tx.ExecContext(ctx, `
INSERT INTO watch_query_retrievals (
    handle, watch_id, project_id, session_id, owner_id, role, visibility_fingerprint,
    persistable, boot_id, rows_json, pinned_count, expires_at, consumed
) VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10, ?11, ?12, ?13)
ON CONFLICT(handle) DO UPDATE SET
    consumed = excluded.consumed,
    pinned_count = excluded.pinned_count`,
		entry.Handle, entry.WatchID, entry.ProjectID, entry.SessionID, entry.OwnerID, entry.Role, entry.VisibilityFingerprint,
		boolToInt(entry.Persistable), entry.BootID, rowsJSON, entry.PinnedCount, entry.ExpiresAt.UTC().Format(time.RFC3339Nano), boolToInt(entry.Consumed),
	)
	return err
}

func (s *SQLStore) LoadActive(ctx context.Context) ([]*Subscription, []*RetrievalEntry, error) {
	if s == nil || s.db == nil {
		return nil, nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT watch_id, handle, invocation_id, schedule_class,
       project_id, session_id, owner_id, role, visibility_fingerprint, workspace_id, baseline_id, catalog_version,
       sql_text, mode, params_json, attached_json, on_json, keys_json, since,
       repeat, expires_at, standing, state, terminal_reason,
       position_json, complete, armed, multiset_json, keyed_json, result_digest,
       occurrence_epoch, examined_through, delivered_through, pending_occ_json,
       consecutive_sql_failures, contention_retry_idx, anchor_time, last_eval_id, last_boot_id,
       pinned_count, retention_counts_json, presentation_reserved_id, presentation_committed_id
FROM watch_query_subscriptions
WHERE state != 'terminal'`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rows.Close() }()

	var subs []*Subscription
	for rows.Next() {
		sub, err := scanSubscriptionRow(rows)
		if err != nil {
			return nil, nil, err
		}
		subs = append(subs, sub)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}

	rRows, err := s.db.QueryContext(ctx, `
SELECT handle, watch_id, project_id, session_id, owner_id, role, visibility_fingerprint,
       persistable, boot_id, rows_json, pinned_count, expires_at, consumed
FROM watch_query_retrievals
WHERE consumed = 0`)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = rRows.Close() }()

	var retrievals []*RetrievalEntry
	for rRows.Next() {
		var e RetrievalEntry
		var persistInt, consumedInt int
		var rowsRaw, expRaw string
		if err := rRows.Scan(
			&e.Handle, &e.WatchID, &e.ProjectID, &e.SessionID, &e.OwnerID, &e.Role, &e.VisibilityFingerprint,
			&persistInt, &e.BootID, &rowsRaw, &e.PinnedCount, &expRaw, &consumedInt,
		); err != nil {
			return nil, nil, err
		}
		e.Persistable = persistInt != 0
		e.Consumed = consumedInt != 0
		exp, err := time.Parse(time.RFC3339Nano, expRaw)
		if err != nil {
			return nil, nil, fmt.Errorf("malformed retrieval expires_at for %s: %w", e.Handle, err)
		}
		e.ExpiresAt = exp.UTC()
		if e.Persistable && rowsRaw != "" && rowsRaw != "[]" {
			if err := json.Unmarshal([]byte(rowsRaw), &e.Rows); err != nil {
				return nil, nil, fmt.Errorf("malformed retrieval rows_json for %s: %w", e.Handle, err)
			}
		}
		retrievals = append(retrievals, &e)
	}
	return subs, retrievals, rRows.Err()
}

func (s *SQLStore) DrainWakeWork(ctx context.Context, limit int) ([]db.WakeWorkRow, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	rows, err := db.DrainWakeWork(ctx, tx, limit)
	if err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rows, nil
}

// scanSubscriptionRow fails closed on any malformed durable JSON or timestamp.
func scanSubscriptionRow(rows *sql.Rows) (*Subscription, error) {
	sub := &Subscription{Position: NewPositionVector(), Multiset: RowMultiset{}, Keyed: KeyedMap{}}
	var classStr, modeStr, sinceStr, stateStr, termStr string
	var paramsRaw, attachedRaw, onRaw, keysRaw, posRaw, msRaw, keyedRaw, digestHex, pendingRaw, countsRaw string
	var repeatInt, standingInt, completeInt, armedInt int
	var expiresRaw, anchorRaw string
	if err := rows.Scan(
		&sub.WatchID, &sub.Handle, &sub.InvocationID, &classStr,
		&sub.Route.ProjectID, &sub.Route.SessionID, &sub.Route.OwnerID, &sub.Route.Role, &sub.Route.VisibilityFingerprint, &sub.Route.WorkspaceID, &sub.Route.BaselineID, &sub.CatalogVersion,
		&sub.Request.SQL, &modeStr, &paramsRaw, &attachedRaw, &onRaw, &keysRaw, &sinceStr,
		&repeatInt, &expiresRaw, &standingInt, &stateStr, &termStr,
		&posRaw, &completeInt, &armedInt, &msRaw, &keyedRaw, &digestHex,
		&sub.OccurrenceEpoch, &sub.ExaminedThrough, &sub.DeliveredThrough, &pendingRaw,
		&sub.ConsecutiveSQLFailures, &sub.ContentionRetryIdx, &anchorRaw, &sub.LastEvalID, &sub.LastBootID,
		&sub.PinnedCount, &countsRaw, &sub.PresentationReservedID, &sub.PresentationCommittedID,
	); err != nil {
		return nil, fmt.Errorf("scan subscription: %w", err)
	}
	sub.Class = ScheduleClass(classStr)
	sub.Request.Mode = sqlshape.Mode(modeStr)
	sub.Request.Since = sqlshape.Since(sinceStr)
	sub.Repeat = repeatInt != 0
	sub.Standing = standingInt != 0
	sub.State = SubscriptionState(stateStr)
	sub.Terminal = TerminalReason(termStr)
	sub.Complete = completeInt != 0
	sub.Armed = armedInt != 0
	sub.Route.CatalogVersion = sub.CatalogVersion

	if err := json.Unmarshal([]byte(paramsRaw), &sub.Request.Params); err != nil {
		return nil, fmt.Errorf("malformed params_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(attachedRaw), &sub.Request.Attached); err != nil {
		return nil, fmt.Errorf("malformed attached_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(onRaw), &sub.Request.On); err != nil {
		return nil, fmt.Errorf("malformed on_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(keysRaw), &sub.Request.Keys); err != nil {
		return nil, fmt.Errorf("malformed keys_json for %s: %w", sub.WatchID, err)
	}
	if expiresRaw != "" {
		t, err := time.Parse(time.RFC3339Nano, expiresRaw)
		if err != nil {
			return nil, fmt.Errorf("malformed expires_at for %s: %w", sub.WatchID, err)
		}
		sub.ExpiresAt = t.UTC()
	}
	anchor, err := time.Parse(time.RFC3339Nano, anchorRaw)
	if err != nil {
		return nil, fmt.Errorf("malformed anchor_time for %s: %w", sub.WatchID, err)
	}
	sub.AnchorTime = anchor.UTC()

	var posList []persistedPositionEntry
	if err := json.Unmarshal([]byte(posRaw), &posList); err != nil {
		return nil, fmt.Errorf("malformed position_json for %s: %w", sub.WatchID, err)
	}
	for _, pe := range posList {
		sub.Position.Entries[StoreKey{Store: pe.Store, Table: pe.Table}] = pe.Revision
	}
	var msMap map[string]int
	if err := json.Unmarshal([]byte(msRaw), &msMap); err != nil {
		return nil, fmt.Errorf("malformed multiset_json for %s: %w", sub.WatchID, err)
	}
	for kHex, c := range msMap {
		b, err := hex.DecodeString(kHex)
		if err != nil || len(b) != 32 {
			return nil, fmt.Errorf("malformed multiset hash for %s", sub.WatchID)
		}
		var h [32]byte
		copy(h[:], b)
		sub.Multiset[h] = c
	}
	var keyedMap map[string]persistedKeyedEntry
	if err := json.Unmarshal([]byte(keyedRaw), &keyedMap); err != nil {
		return nil, fmt.Errorf("malformed keyed_json for %s: %w", sub.WatchID, err)
	}
	for kHex, ke := range keyedMap {
		kb, err1 := hex.DecodeString(kHex)
		rb, err2 := hex.DecodeString(ke.RowHash)
		if err1 != nil || err2 != nil || len(kb) != 32 || len(rb) != 32 {
			return nil, fmt.Errorf("malformed keyed hash for %s", sub.WatchID)
		}
		var kh, rh [32]byte
		copy(kh[:], kb)
		copy(rh[:], rb)
		sub.Keyed[kh] = KeyedEntry{RowHash: rh, KeyValues: ke.KeyValues}
	}
	if digestHex != "" {
		b, err := hex.DecodeString(digestHex)
		if err != nil || len(b) != 32 {
			return nil, fmt.Errorf("malformed result_digest for %s", sub.WatchID)
		}
		copy(sub.ResultDigest[:], b)
	}
	if err := json.Unmarshal([]byte(pendingRaw), &sub.PendingOccRows); err != nil {
		return nil, fmt.Errorf("malformed pending_occ_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(countsRaw), &sub.Counts); err != nil {
		return nil, fmt.Errorf("malformed retention_counts_json for %s: %w", sub.WatchID, err)
	}
	return sub, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
