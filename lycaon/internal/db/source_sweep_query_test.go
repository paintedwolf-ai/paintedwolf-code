package db

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSourceSweepCandidatesUseIndexedPages(t *testing.T) {
	database, err := Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "open store", err)
	t.Cleanup(func() { _ = database.Close() })
	for _, tc := range []struct {
		name, query string
		args        []any
	}{
		{"snapshots", listSourceSnapshotSweepCandidates, []any{"2099-01-01", "2000-01-01", "id", 128}},
		{"manifests", listSourceManifestSweepCandidates, []any{"id", 64}},
		{"chunks", listSourceChunkSweepCandidates, []any{"id", 128}},
		{"staging", listSourceStagingSweepCandidates, []any{"build", "path", 2048}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := database.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+tc.query, tc.args...)
			testutil.FailErr(t, "explain candidates", err)
			defer func() { _ = rows.Close() }()
			indexed := false
			for rows.Next() {
				var id, parent, unused int
				var detail string
				testutil.FailErr(t, "read plan", rows.Scan(&id, &parent, &unused, &detail))
				if strings.HasPrefix(detail, "SCAN ") || strings.Contains(detail, "TEMP B-TREE") {
					t.Fatalf("unbounded candidate work: %s", detail)
				}
				indexed = indexed || strings.HasPrefix(detail, "SEARCH ")
			}
			testutil.FailErr(t, "finish plan", rows.Err())
			if !indexed {
				t.Fatal("candidate page has no indexed seek")
			}
		})
	}
}

// Reference checks use the partial indexes, so a deletion transaction's cost does
// not include a full read of the scan and inventory tables per candidate.
func TestSourceSnapshotDeleteChecksUsePartialIndexes(t *testing.T) {
	database, err := Open(filepath.Join(t.TempDir(), "store.db"))
	testutil.FailErr(t, "open store", err)
	t.Cleanup(func() { _ = database.Close() })
	rows, err := database.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+deleteUnreferencedSourceSnapshot, "id", "2099-01-01")
	testutil.FailErr(t, "explain delete", err)
	defer func() { _ = rows.Close() }()
	var sawCodeScans, sawInventory bool
	for rows.Next() {
		var id, parent, unused int
		var detail string
		testutil.FailErr(t, "read plan", rows.Scan(&id, &parent, &unused, &detail))
		if strings.HasPrefix(detail, "SCAN code_scans") || strings.HasPrefix(detail, "SCAN source_inventory_state") {
			t.Fatalf("reference check reads a whole table: %s", detail)
		}
		if strings.Contains(detail, "SEARCH code_scans") {
			sawCodeScans = true
		}
		if strings.Contains(detail, "SEARCH source_inventory_state") {
			sawInventory = true
		}
	}
	testutil.FailErr(t, "finish plan", rows.Err())
	if !sawCodeScans || !sawInventory {
		t.Fatalf("delete plan missing indexed reference checks: code_scans=%v source_inventory_state=%v", sawCodeScans, sawInventory)
	}

	// Behavioral guard: a snapshot referenced by a code_scan is never deleted,
	// while an unreferenced control snapshot is deleted.
	ctx := t.Context()
	for _, snapID := range []string{"snap-referenced", "snap-unreferenced"} {
		_, err = database.ExecContext(ctx, `
			INSERT INTO source_snapshots (id, roots_key, merkle_sha256, file_count, total_bytes, capture_quality, created_ts)
			VALUES (?, 'rk', 'sha', 0, 0, 'exact', '2026-01-01T00:00:00Z')`, snapID)
		testutil.FailErr(t, "seed "+snapID, err)
	}
	_, err = database.ExecContext(ctx, `
		INSERT INTO code_scans (id, canonical_path, categories_json, status, created_at, reuse_key, source_snapshot_id)
		VALUES ('scan-1', '/proj', '["sast"]', 'pending', '2026-01-01T00:00:00Z', 'rk', 'snap-referenced')`)
	testutil.FailErr(t, "seed referencing code_scan", err)

	q := New(database)
	for _, snapID := range []string{"snap-referenced", "snap-unreferenced"} {
		_, err = q.DeleteUnreferencedSourceSnapshot(ctx, DeleteUnreferencedSourceSnapshotParams{
			ID:            snapID,
			CreatedBefore: "2099-01-01T00:00:00Z",
		})
		testutil.FailErr(t, "delete "+snapID, err)
	}
	var keptRef, keptUnref int
	testutil.FailErr(t, "check referenced snapshot", database.QueryRowContext(ctx, `SELECT count(*) FROM source_snapshots WHERE id = 'snap-referenced'`).Scan(&keptRef))
	testutil.FailErr(t, "check unreferenced snapshot", database.QueryRowContext(ctx, `SELECT count(*) FROM source_snapshots WHERE id = 'snap-unreferenced'`).Scan(&keptUnref))
	if keptRef != 1 || keptUnref != 0 {
		t.Fatalf("snapshots after sweep: referenced=%d unreferenced=%d, want 1 and 0", keptRef, keptUnref)
	}
}
