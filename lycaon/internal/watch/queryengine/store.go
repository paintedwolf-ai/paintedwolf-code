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
// handles, and presentation reservations in SQLite so a fresh Engine recovers
// across host restarts without relying on live memory or wake hints.
type DurableStore interface {
	SaveSubscription(ctx context.Context, sub *Subscription) error
	DeleteSubscription(ctx context.Context, watchID string) error
	SaveRetrieval(ctx context.Context, entry *RetrievalEntry) error
	MarkRetrievalConsumed(ctx context.Context, handle string) error
	LoadActive(ctx context.Context) ([]*Subscription, []*RetrievalEntry, error)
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

func (s *SQLStore) SaveSubscription(ctx context.Context, sub *Subscription) error {
	if s == nil || s.db == nil {
		return nil
	}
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
	// Never persist HMAC keys or non-persistable row content; only row hashes and retained keys.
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
	// Strip non-persistable row bodies from pending occurrences (preserve seq/epoch).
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

	_, err = s.db.ExecContext(ctx, `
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

func (s *SQLStore) DeleteSubscription(ctx context.Context, watchID string) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM watch_query_subscriptions WHERE watch_id = ?`, watchID)
	return err
}

func (s *SQLStore) SaveRetrieval(ctx context.Context, entry *RetrievalEntry) error {
	if s == nil || s.db == nil {
		return nil
	}
	// Never persist non-persistable row content to SQLite (SD21 §13).
	rowsJSON := "[]"
	if entry.Persistable && len(entry.Rows) > 0 {
		b, err := json.Marshal(entry.Rows)
		if err != nil {
			return err
		}
		rowsJSON = string(b)
	}
	_, err := s.db.ExecContext(ctx, `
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

func (s *SQLStore) MarkRetrievalConsumed(ctx context.Context, handle string) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `UPDATE watch_query_retrievals SET consumed = 1, pinned_count = 0 WHERE handle = ?`, handle)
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
		if exp, err := time.Parse(time.RFC3339Nano, expRaw); err == nil {
			e.ExpiresAt = exp.UTC()
		}
		if e.Persistable && rowsRaw != "" && rowsRaw != "[]" {
			_ = json.Unmarshal([]byte(rowsRaw), &e.Rows)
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

	_ = json.Unmarshal([]byte(paramsRaw), &sub.Request.Params)
	_ = json.Unmarshal([]byte(attachedRaw), &sub.Request.Attached)
	_ = json.Unmarshal([]byte(onRaw), &sub.Request.On)
	_ = json.Unmarshal([]byte(keysRaw), &sub.Request.Keys)
	if expiresRaw != "" {
		if t, err := time.Parse(time.RFC3339Nano, expiresRaw); err == nil {
			sub.ExpiresAt = t.UTC()
		}
	}
	if t, err := time.Parse(time.RFC3339Nano, anchorRaw); err == nil {
		sub.AnchorTime = t.UTC()
	}
	var posList []persistedPositionEntry
	if json.Unmarshal([]byte(posRaw), &posList) == nil {
		for _, pe := range posList {
			sub.Position.Entries[StoreKey{Store: pe.Store, Table: pe.Table}] = pe.Revision
		}
	}
	var msMap map[string]int
	if json.Unmarshal([]byte(msRaw), &msMap) == nil {
		for kHex, c := range msMap {
			if b, err := hex.DecodeString(kHex); err == nil && len(b) == 32 {
				var h [32]byte
				copy(h[:], b)
				sub.Multiset[h] = c
			}
		}
	}
	var keyedMap map[string]persistedKeyedEntry
	if json.Unmarshal([]byte(keyedRaw), &keyedMap) == nil {
		for kHex, ke := range keyedMap {
			kb, err1 := hex.DecodeString(kHex)
			rb, err2 := hex.DecodeString(ke.RowHash)
			if err1 == nil && err2 == nil && len(kb) == 32 && len(rb) == 32 {
				var kh, rh [32]byte
				copy(kh[:], kb)
				copy(rh[:], rb)
				sub.Keyed[kh] = KeyedEntry{RowHash: rh, KeyValues: ke.KeyValues}
			}
		}
	}
	if b, err := hex.DecodeString(digestHex); err == nil && len(b) == 32 {
		copy(sub.ResultDigest[:], b)
	}
	_ = json.Unmarshal([]byte(pendingRaw), &sub.PendingOccRows)
	_ = json.Unmarshal([]byte(countsRaw), &sub.Counts)
	return sub, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
