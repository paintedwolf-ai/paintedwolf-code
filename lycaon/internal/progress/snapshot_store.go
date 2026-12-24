package progress

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

func querySnapshot(ctx context.Context, queries *db.Queries, key string) (Snapshot, error) {
	header, err := queries.GetSessionProgressHeader(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return snapshotFromDB("", nil, "", 0, 1, 1), nil
	}
	if err != nil {
		return Snapshot{}, err
	}
	items, err := queries.ListSessionProgressItems(ctx, key)
	if err != nil {
		return Snapshot{}, err
	}
	checks, err := queryChecks(ctx, queries, key)
	if err != nil {
		return Snapshot{}, err
	}
	current := make(map[string]*VerificationRecord, len(checks))
	for _, c := range checks {
		current[c.ItemID] = c.Record
	}
	rows := make([]Row, len(items))
	for i, it := range items {
		rows[i] = Row{Verification: current[it.ItemID],
			ID:    it.ItemID,
			State: it.State,
			Label: it.Label,
		}
	}
	return snapshotFromDB(
		header.WorkflowRunID,
		rows,
		header.UpdatedAt,
		uint64(header.DocumentVersion), //nolint:gosec // G115 — constrained >= 1 in SQLite.
		uint64(header.NextItemSeq),     //nolint:gosec // G115 — constrained >= 1 in SQLite.
		uint64(header.NextCheckSeq),    //nolint:gosec // G115 — constrained >= 1 in SQLite.
	), nil
}

// Check is one check declared for a plan item. SupersededBy is the check that
// replaced it, or zero for the item's current one.
type Check struct {
	ItemID       string
	SupersededBy uint64
	Record       *VerificationRecord
}

// queryChecks reads the session's checks in the order they were numbered.
func queryChecks(ctx context.Context, queries *db.Queries, key string) ([]Check, error) {
	stored, err := queries.ListSessionProgressChecks(ctx, key)
	if err != nil {
		return nil, err
	}
	out := make([]Check, len(stored))
	latest := map[string]int{}
	for i, row := range stored {
		record := &VerificationRecord{}
		if err := json.Unmarshal([]byte(row.RecordJson), record); err != nil {
			return nil, fmt.Errorf("decode check %d of %s: %w", row.CheckID, row.ItemID, err)
		}
		record.CheckID = uint64(row.CheckID)       //nolint:gosec // G115 — constrained >= 1 in SQLite.
		record.appliedSeq = uint64(row.AppliedSeq) //nolint:gosec // G115 — constrained >= 1 in SQLite.
		out[i] = Check{ItemID: row.ItemID, Record: record}
		if prior, ok := latest[row.ItemID]; ok {
			out[prior].SupersededBy = record.CheckID
		}
		latest[row.ItemID] = i
	}
	return out, nil
}

// Checks reads every check of the session's plan, replaced ones included.
func (s *SQLStore) Checks(ctx context.Context, sessionID string) ([]Check, error) {
	if s == nil || s.queries == nil {
		return nil, fmt.Errorf("progress store not configured")
	}
	return queryChecks(ctx, s.queries, normalizeKey(sessionID))
}

// Snapshot reads the current session progress header and ordered items.
func (s *SQLStore) Snapshot(ctx context.Context, sessionID string) (Snapshot, error) {
	if err := ctx.Err(); err != nil {
		return Snapshot{}, err
	}
	if s == nil || s.queries == nil {
		return Snapshot{}, fmt.Errorf("progress store not configured")
	}
	return querySnapshot(ctx, s.queries, normalizeKey(sessionID))
}

func nextSnapshotTime(previous string) time.Time {
	now := time.Now().UTC()
	if before, err := time.Parse(time.RFC3339Nano, previous); err == nil && !now.After(before) {
		return before.Add(time.Nanosecond)
	}
	return now
}
