package progress

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/db"
)

func querySnapshot(ctx context.Context, tx db.DBTX, key string) (Snapshot, error) {
	snapshot, _, err := queryPlan(ctx, tx, key)
	return snapshot, err
}

// queryPlan reads the plan and every check of its items by number, replaced ones
// included. The checks of removed items stay in the session's events only.
func queryPlan(ctx context.Context, tx db.DBTX, key string) (Snapshot, []Check, error) {
	queries := db.New(tx)
	header, err := queries.GetSessionProgressHeader(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return snapshotFromDB("", nil, "", 0, 1, 1), nil, nil
	}
	if err != nil {
		return Snapshot{}, nil, err
	}
	items, err := queries.ListSessionProgressItems(ctx, key)
	if err != nil {
		return Snapshot{}, nil, err
	}
	checks, err := itemChecks(ctx, tx, key, items)
	if err != nil {
		return Snapshot{}, nil, err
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
	), checks, nil
}

func itemChecks(ctx context.Context, tx db.DBTX, key string, items []db.ListSessionProgressItemsRow) ([]Check, error) {
	if len(items) == 0 {
		return nil, nil
	}
	checks, err := ChecksTx(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(checks, func(c Check) bool {
		return !slices.ContainsFunc(items, func(it db.ListSessionProgressItemsRow) bool { return it.ItemID == c.ItemID })
	}), nil
}

// Plan reads the session's plan and every check of its items, replaced ones
// included, as they are at one moment.
func (s *SQLStore) Plan(ctx context.Context, sessionID string) (snapshot Snapshot, checks []Check, err error) {
	err = s.reading(ctx, func(tx db.DBTX) error {
		snapshot, checks, err = queryPlan(ctx, tx, normalizeKey(sessionID))
		return err
	})
	return snapshot, checks, err
}

// Snapshot reads the current session progress header and ordered items.
func (s *SQLStore) Snapshot(ctx context.Context, sessionID string) (snapshot Snapshot, err error) {
	err = s.reading(ctx, func(tx db.DBTX) error {
		snapshot, err = querySnapshot(ctx, tx, normalizeKey(sessionID))
		return err
	})
	return snapshot, err
}

// reading shows items and the events of their checks as one commit left them.
func (s *SQLStore) reading(ctx context.Context, read func(db.DBTX) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.database == nil {
		return fmt.Errorf("progress store not configured")
	}
	reader, ok := s.database.(db.ReadHandle)
	if !ok {
		return read(s.database)
	}
	tx, err := reader.BeginReadTx(ctx)
	if err != nil {
		return err
	}
<<<<<<< current
	key := normalizeKey(sessionID)
	if s.database == nil {
		return querySnapshot(ctx, s.queries, key)
	}
	tx, err := db.BeginReadSnapshot(ctx, s.database)
	if err != nil {
		return Snapshot{}, err
	}
	defer func() { _ = tx.Rollback() }()
	return querySnapshot(ctx, s.queries.WithTx(tx), key)
=======
	defer func() { _ = tx.Rollback() }()
	return read(tx)
>>>>>>> source
}

func nextSnapshotTime(previous string) time.Time {
	now := time.Now().UTC()
	if before, err := time.Parse(time.RFC3339Nano, previous); err == nil && !now.After(before) {
		return before.Add(time.Nanosecond)
	}
	return now
}
