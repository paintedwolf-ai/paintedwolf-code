package queryengine

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
)

type persistedPositionEntry struct {
	Database string `json:"database,omitempty"`
	Root     string `json:"root,omitempty"`
	Store    string `json:"store"`
	Table    string `json:"table,omitempty"`
	Revision int64  `json:"revision"`
}

type persistedKeyedEntry struct {
	RowHash   string                `json:"row_hash"`
	KeyValues []sqlshape.ParamValue `json:"key_values,omitempty"`
}

type serializedSubFields struct {
	includedResultsJSON                        string
	paramsJSON, attachedJSON, onJSON, keysJSON string
	posJSON, msJSON, keyedJSON, pendingJSON    string
	countsJSON, expiresAt, normalized, now     string
	savedJSON                                  string
}

func serializeSubFields(sub *Subscription) (serializedSubFields, error) {
	var f serializedSubFields
	inc := sub.Route.IncludedResults
	if inc == nil {
		inc = []string{}
	}
	b, err := json.Marshal(inc)
	if err != nil {
		return f, err
	}
	f.includedResultsJSON = string(b)
	b, err = json.Marshal(sub.Request.Params)
	if err != nil {
		return f, err
	}
	f.paramsJSON = string(b)
	b, err = json.Marshal(sub.Request.Attached)
	if err != nil {
		return f, err
	}
	f.attachedJSON = string(b)
	b, err = json.Marshal(sub.Request.On)
	if err != nil {
		return f, err
	}
	f.onJSON = string(b)
	b, err = json.Marshal(sub.Request.Keys)
	if err != nil {
		return f, err
	}
	f.keysJSON = string(b)

	posList := make([]persistedPositionEntry, 0, len(sub.Position.Entries))
	for k, rev := range sub.Position.Entries {
		posList = append(posList, persistedPositionEntry{Database: k.Database, Root: k.Root, Store: k.Store, Table: k.Table, Revision: rev})
	}
	b, err = json.Marshal(posList)
	if err != nil {
		return f, err
	}
	f.posJSON = string(b)

	msMap := make(map[string]int, len(sub.Multiset))
	for h, c := range sub.Multiset {
		msMap[hex.EncodeToString(h[:])] = c
	}
	b, err = json.Marshal(msMap)
	if err != nil {
		return f, err
	}
	f.msJSON = string(b)

	keyedMap := make(map[string]persistedKeyedEntry, len(sub.Keyed))
	for kh, ke := range sub.Keyed {
		keyedMap[hex.EncodeToString(kh[:])] = persistedKeyedEntry{
			RowHash:   hex.EncodeToString(ke.RowHash[:]),
			KeyValues: ke.KeyValues,
		}
	}
	b, err = json.Marshal(keyedMap)
	if err != nil {
		return f, err
	}
	f.keyedJSON = string(b)

	pending := make([]Row, len(sub.PendingOccRows))
	for i, r := range sub.PendingOccRows {
		// Never persist raw row bodies in watch_query_subscriptions.pending_occ_json;
		// keep only durable occurrence key metadata.
		pending[i] = Row{
			OccurrenceEpoch: r.OccurrenceEpoch,
			OccurrenceSeq:   r.OccurrenceSeq,
			DueInstant:      r.DueInstant,
			Persistable:     r.Persistable,
		}
	}
	b, err = json.Marshal(pending)
	if err != nil {
		return f, err
	}
	f.pendingJSON = string(b)

	b, err = json.Marshal(sub.Counts)
	if err != nil {
		return f, err
	}
	f.countsJSON = string(b)
	saved := sub.Request.Saved
	if saved == nil {
		saved = []sqlshape.SavedObject{}
	}
	b, err = json.Marshal(saved)
	if err != nil {
		return f, err
	}
	f.savedJSON = string(b)

	if !sub.ExpiresAt.IsZero() {
		f.expiresAt = sub.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	f.normalized = sub.Request.SQL
	if sub.Analysis != nil && sub.Analysis.NormalizedSQL != "" {
		f.normalized = sub.Analysis.NormalizedSQL
	}
	f.now = time.Now().UTC().Format(time.RFC3339Nano)
	return f, nil
}

// prepareEnvelopeForPersistence enforces SD21 §13 persistence and compaction:
//   - Persistable rows go through RetainedBodyStore (with screening and
//     lifetime) when configured, storing only the retained-body handle in SQLite.
//   - Non-persistable row content NEVER enters SQLite and NEVER turns into
//     empty-shell rows in env.Rows; instead, non-persistable rows are omitted
//     from Rows, DeliveredCount reflects only actual rows, CompactedCount
//     records how many rows were compacted, and occurrence keys are preserved
//     separately in OccurrenceKeys.
func prepareEnvelopeForPersistence(ctx context.Context, env DeliveryEnvelope, retained RetainedBodyStore, expiresAt time.Time) (DeliveryEnvelope, error) {
	out := env
	if len(env.Rows) == 0 {
		return out, nil
	}
	var persistableRows []Row
	var occKeys []OccurrenceKeyRef
	compacted := 0
	for _, r := range env.Rows {
		if r.Persistable {
			persistableRows = append(persistableRows, r)
		} else {
			compacted++
			if r.OccurrenceSeq > 0 {
				occKeys = append(occKeys, OccurrenceKeyRef{
					Epoch: r.OccurrenceEpoch,
					Seq:   r.OccurrenceSeq,
				})
			}
		}
	}
	if compacted > 0 {
		out.CompactedCount += compacted
		if len(occKeys) > 0 {
			out.OccurrenceKeys = append(out.OccurrenceKeys, occKeys...)
		}
		if len(persistableRows) == 0 {
			out.EvidenceExpired = true
		}
	}
	if len(persistableRows) > 0 {
		if retained == nil {
			return DeliveryEnvelope{}, ErrRetainedStoreRequired
		}
		if expiresAt.IsZero() {
			expiresAt = env.DeliveredAt.Add(DefaultHandleLifetime)
		}
		refHandle, err := retained.StoreRetainedRows(ctx, env.WatchID, env.PresentationID, persistableRows, expiresAt)
		if err != nil {
			return DeliveryEnvelope{}, err
		}
		out.RetainedBodyHandle = refHandle
		out.Rows = nil
		out.DeliveredCount = len(persistableRows)
		return out, nil
	}
	out.Rows = nil
	out.DeliveredCount = 0
	return out, nil
}

func scanSubscriptionRow(rows *sql.Rows) (*Subscription, error) {
	sub, _, err := scanSubscriptionInternal(rows, false)
	return sub, err
}

func scanSubscriptionWithEnvelopeRow(rows *sql.Rows) (*Subscription, string, error) {
	return scanSubscriptionInternal(rows, true)
}

func scanSubscriptionInternal(rows *sql.Rows, withEnvelope bool) (*Subscription, string, error) {
	sub := &Subscription{Position: NewPositionVector(), Multiset: RowMultiset{}, Keyed: KeyedMap{}}
	var classStr, modeStr, sinceStr, stateStr, termStr string
	var includedRaw, paramsRaw, attachedRaw, onRaw, keysRaw, posRaw, msRaw, keyedRaw, digestHex, pendingRaw, countsRaw, savedRaw string
	var repeatInt, standingInt, completeInt, armedInt int
	var expiresRaw, anchorRaw, envRaw string
	dest := []any{
		&sub.WatchID, &sub.Handle, &sub.InvocationID, &classStr,
		&sub.Route.ProjectID, &sub.Route.SessionID, &sub.Route.OwnerID, &sub.Route.Role, &sub.Route.VisibilityFingerprint, &sub.Route.WorkspaceID, &sub.Route.BaselineID, &includedRaw, &sub.CatalogVersion,
		&sub.Request.SQL, &sub.Request.Database, &modeStr, &paramsRaw, &attachedRaw, &onRaw, &keysRaw, &sinceStr,
		&repeatInt, &sub.DeliveryMode, &expiresRaw, &standingInt, &stateStr, &termStr,
		&posRaw, &completeInt, &armedInt, &msRaw, &keyedRaw, &digestHex,
		&sub.OccurrenceEpoch, &sub.ExaminedThrough, &sub.DeliveredThrough, &pendingRaw,
		&sub.ConsecutiveSQLFailures, &sub.ContentionRetryIdx, &anchorRaw, &sub.LastEvalID, &sub.LastBootID,
		&sub.PinnedCount, &countsRaw, &sub.PresentationReservedID, &sub.PresentationCommittedID, &savedRaw,
	}
	if withEnvelope {
		dest = append(dest, &envRaw)
	}
	if err := rows.Scan(dest...); err != nil {
		return nil, "", fmt.Errorf("scan subscription: %w", err)
	}
	sub.Class = ScheduleClass(classStr)
	sub.Request.Mode = sqlshape.Mode(modeStr)
	sub.Request.Since = sqlshape.Since(sinceStr)
	sub.Repeat = repeatInt != 0
	sub.Standing = standingInt != 0
	sub.Request.Standing = sub.Standing
	sub.State = SubscriptionState(stateStr)
	sub.Terminal = TerminalReason(termStr)
	sub.Complete = completeInt != 0
	sub.Armed = armedInt != 0
	sub.Route.CatalogVersion = sub.CatalogVersion

	if err := json.Unmarshal([]byte(includedRaw), &sub.Route.IncludedResults); err != nil {
		return nil, "", fmt.Errorf("malformed included_results_json for %s: %w", sub.WatchID, err)
	}

	if err := json.Unmarshal([]byte(paramsRaw), &sub.Request.Params); err != nil {
		return nil, "", fmt.Errorf("malformed params_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(attachedRaw), &sub.Request.Attached); err != nil {
		return nil, "", fmt.Errorf("malformed attached_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(onRaw), &sub.Request.On); err != nil {
		return nil, "", fmt.Errorf("malformed on_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(keysRaw), &sub.Request.Keys); err != nil {
		return nil, "", fmt.Errorf("malformed keys_json for %s: %w", sub.WatchID, err)
	}
	if expiresRaw != "" {
		t, err := time.Parse(time.RFC3339Nano, expiresRaw)
		if err != nil {
			return nil, "", fmt.Errorf("malformed expires_at for %s: %w", sub.WatchID, err)
		}
		sub.ExpiresAt = t.UTC()
	}
	anchor, err := time.Parse(time.RFC3339Nano, anchorRaw)
	if err != nil {
		return nil, "", fmt.Errorf("malformed anchor_time for %s: %w", sub.WatchID, err)
	}
	sub.AnchorTime = anchor.UTC()

	var posList []persistedPositionEntry
	if err := json.Unmarshal([]byte(posRaw), &posList); err != nil {
		return nil, "", fmt.Errorf("malformed position_json for %s: %w", sub.WatchID, err)
	}
	for _, pe := range posList {
		sub.Position.Entries[StoreKey{Database: pe.Database, Root: pe.Root, Store: pe.Store, Table: pe.Table}] = pe.Revision
	}
	var msMap map[string]int
	if err := json.Unmarshal([]byte(msRaw), &msMap); err != nil {
		return nil, "", fmt.Errorf("malformed multiset_json for %s: %w", sub.WatchID, err)
	}
	for kHex, c := range msMap {
		b, err := hex.DecodeString(kHex)
		if err != nil || len(b) != 32 {
			return nil, "", fmt.Errorf("malformed multiset hash for %s", sub.WatchID)
		}
		var h [32]byte
		copy(h[:], b)
		sub.Multiset[h] = c
	}
	var keyedMap map[string]persistedKeyedEntry
	if err := json.Unmarshal([]byte(keyedRaw), &keyedMap); err != nil {
		return nil, "", fmt.Errorf("malformed keyed_json for %s: %w", sub.WatchID, err)
	}
	for kHex, ke := range keyedMap {
		kb, err1 := hex.DecodeString(kHex)
		rb, err2 := hex.DecodeString(ke.RowHash)
		if err1 != nil || err2 != nil || len(kb) != 32 || len(rb) != 32 {
			return nil, "", fmt.Errorf("malformed keyed hash for %s", sub.WatchID)
		}
		var kh, rh [32]byte
		copy(kh[:], kb)
		copy(rh[:], rb)
		sub.Keyed[kh] = KeyedEntry{RowHash: rh, KeyValues: ke.KeyValues}
	}
	if digestHex != "" {
		b, err := hex.DecodeString(digestHex)
		if err != nil || len(b) != 32 {
			return nil, "", fmt.Errorf("malformed result_digest for %s", sub.WatchID)
		}
		copy(sub.ResultDigest[:], b)
	}
	if err := json.Unmarshal([]byte(pendingRaw), &sub.PendingOccRows); err != nil {
		return nil, "", fmt.Errorf("malformed pending_occ_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(countsRaw), &sub.Counts); err != nil {
		return nil, "", fmt.Errorf("malformed retention_counts_json for %s: %w", sub.WatchID, err)
	}
	if err := json.Unmarshal([]byte(savedRaw), &sub.Request.Saved); err != nil {
		return nil, "", fmt.Errorf("malformed saved_objects_json for %s: %w", sub.WatchID, err)
	}
	return sub, envRaw, nil
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
