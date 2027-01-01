package db

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestFolderVariablesMigrationBackfillsInAttachOrder(t *testing.T) {
	ctx := context.Background()
	storePath := copyReleasedStore(t, "1.0.2")

	// Seed colliding folder labels into the v1.0.2 (revision 4) store before upgrading.
	raw, err := sql.Open("sqlite", storePath)
	testutil.FailErr(t, "open v1.0.2 fixture", err)
	_, err = raw.ExecContext(ctx, `INSERT INTO projects (id, name, last_opened_at, created_at, roots_generation, starred, trust_enabled, trust_read_baseline) VALUES ('p-var-test', 'Var Test', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 0, 0, '{}', '{}')`)
	testutil.FailErr(t, "insert test project", err)
	_, err = raw.ExecContext(ctx, `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind) VALUES
		('r-1', 'p-var-test', '/tmp/fp01-a', 'my.app', 1, '2026-01-01T00:00:01Z', 'attached'),
		('r-2', 'p-var-test', '/tmp/fp01-b', 'my_app_2', 0, '2026-01-01T00:00:02Z', 'attached'),
		('r-3', 'p-var-test', '/tmp/fp01-c', 'my-app', 0, '2026-01-01T00:00:03Z', 'attached'),
		('r-4', 'p-var-test', '/tmp/fp01-d', 'git-tools', 0, '2026-01-01T00:00:04Z', 'attached'),
		('r-5', 'p-var-test', '/tmp/fp01-e', 'Output', 0, '2026-01-01T00:00:05Z', 'attached'),
		('r-6', 'p-var-test', '/tmp/fp01-f', 'output-2', 0, '2026-01-01T00:00:06Z', 'attached')`)
	testutil.FailErr(t, "insert test roots", err)
	testutil.FailErr(t, "close seeded v1.0.2 fixture", raw.Close())

	snapshotTaken := false
	upgraded, err := OpenWithOptions(ctx, storePath, UpgradeHooks{
		Before: func(context.Context, UpgradeSource, migrations.Plan) error {
			snapshotTaken = true
			return nil
		},
	}, StoreOptions{})
	testutil.FailErr(t, "upgrade v1.0.2 store", err)
	defer func() { _ = upgraded.Close() }()

	if !snapshotTaken {
		t.Fatal("expected Before recovery snapshot hook to run before migration")
	}

	want := map[string]string{
		"r-1": "my_app",
		"r-2": "my_app_2",
		"r-3": "my_app_3",
		"r-4": "folder_git_tools",
		"r-5": "output_3",
		"r-6": "output_2",
	}
	for id, wantVar := range want {
		var got string
		testutil.FailErr(t, "query backfilled variable "+id, upgraded.QueryRowContext(ctx, `SELECT variable FROM project_roots WHERE id = ?`, id).Scan(&got))
		if got != wantVar {
			t.Fatalf("root %s variable = %q, want %q", id, got, wantVar)
		}
	}

	// A project whose folder carries a host label cannot be read.
	labels, err := upgraded.QueryContext(ctx, `SELECT label FROM project_roots WHERE kind != 'outside'`)
	testutil.FailErr(t, "query labels", err)
	defer func() { _ = labels.Close() }()
	for labels.Next() {
		var label string
		testutil.FailErr(t, "scan label", labels.Scan(&label))
		if projectroot.IsVirtualRootLabel(label) {
			t.Errorf("a folder keeps the host label %q", label)
		}
	}
	testutil.FailErr(t, "read labels", labels.Err())

	var outsideWithVar int
	testutil.FailErr(t, "check outside variable", upgraded.QueryRowContext(ctx, `SELECT COUNT(*) FROM project_roots WHERE kind = 'outside' AND variable != ''`).Scan(&outsideWithVar))
	if outsideWithVar != 0 {
		t.Fatalf("outside rows with non-empty variable = %d, want 0", outsideWithVar)
	}

	// Unknown shape refuses without mutation.
	unknownPath := copyReleasedStore(t, "1.0.2")
	uRaw, err := sql.Open("sqlite", unknownPath)
	testutil.FailErr(t, "open unknown shape fixture", err)
	_, err = uRaw.ExecContext(ctx, `CREATE TABLE unknown_drift_fixture(id INTEGER PRIMARY KEY)`)
	testutil.FailErr(t, "mutate schema to unknown shape", err)
	testutil.FailErr(t, "close unknown shape fixture", uRaw.Close())

	if _, err := OpenWithOptions(ctx, unknownPath, UpgradeHooks{}, StoreOptions{}); err == nil {
		t.Fatal("expected unknown schema shape to refuse without mutation")
	}
}

func TestFolderVariablesMigrationReservedPrefixCollisionsTerminate(t *testing.T) {
	ctx := context.Background()
	storePath := copyReleasedStore(t, "1.0.2")

	raw, err := sql.Open("sqlite", storePath)
	testutil.FailErr(t, "open v1.0.2 fixture", err)
	_, err = raw.ExecContext(ctx, `INSERT INTO projects (id, name, last_opened_at, created_at, roots_generation, starred, trust_enabled, trust_read_baseline) VALUES ('p-res-prefix', 'Reserved Prefix', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z', 0, 0, '{}', '{}')`)
	testutil.FailErr(t, "insert test project", err)
	_, err = raw.ExecContext(ctx, `INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at, kind) VALUES
		('r-git-1', 'p-res-prefix', '/tmp/rp-git-1', 'git', 1, '2026-01-01T00:00:01Z', 'attached'),
		('r-git-2', 'p-res-prefix', '/tmp/rp-git-2', '.git', 0, '2026-01-01T00:00:02Z', 'attached'),
		('r-git-3', 'p-res-prefix', '/tmp/rp-git-3', 'git-', 0, '2026-01-01T00:00:03Z', 'attached'),
		('r-lycaon-1', 'p-res-prefix', '/tmp/rp-lycaon-1', 'lycaon', 0, '2026-01-01T00:00:04Z', 'attached'),
		('r-lycaon-2', 'p-res-prefix', '/tmp/rp-lycaon-2', '.lycaon', 0, '2026-01-01T00:00:05Z', 'attached'),
		('r-ld-1', 'p-res-prefix', '/tmp/rp-ld-1', 'ld', 0, '2026-01-01T00:00:06Z', 'attached'),
		('r-ld-2', 'p-res-prefix', '/tmp/rp-ld-2', '.ld', 0, '2026-01-01T00:00:07Z', 'attached'),
		('r-dyld-1', 'p-res-prefix', '/tmp/rp-dyld-1', 'dyld', 0, '2026-01-01T00:00:08Z', 'attached'),
		('r-dyld-2', 'p-res-prefix', '/tmp/rp-dyld-2', '.dyld', 0, '2026-01-01T00:00:09Z', 'attached'),
		('r-lc-1', 'p-res-prefix', '/tmp/rp-lc-1', 'lc', 0, '2026-01-01T00:00:10Z', 'attached'),
		('r-lc-2', 'p-res-prefix', '/tmp/rp-lc-2', '.lc', 0, '2026-01-01T00:00:11Z', 'attached')`)
	testutil.FailErr(t, "insert colliding reserved-prefix roots", err)
	testutil.FailErr(t, "close seeded v1.0.2 fixture", raw.Close())

	type openResult struct {
		store *Store
		err   error
	}
	done := make(chan openResult, 1)
	go func() {
		s, openErr := OpenWithOptions(ctx, storePath, UpgradeHooks{
			Before: func(context.Context, UpgradeSource, migrations.Plan) error {
				return nil
			},
		}, StoreOptions{})
		done <- openResult{store: s, err: openErr}
	}()
	var upgraded *Store
	select {
	case res := <-done:
		testutil.FailErr(t, "upgrade v1.0.2 store with reserved-prefix collisions", res.err)
		upgraded = res.store
	case <-time.After(60 * time.Second):
		t.Fatal("FolderVariables migration did not finish within 60s for reserved-prefix collisions")
	}
	defer func() { _ = upgraded.Close() }()

	want := map[string]string{
		"r-git-1":    "git",
		"r-git-2":    "folder_git",
		"r-git-3":    "folder_git_2",
		"r-lycaon-1": "lycaon",
		"r-lycaon-2": "folder_lycaon",
		"r-ld-1":     "ld",
		"r-ld-2":     "folder_ld",
		"r-dyld-1":   "dyld",
		"r-dyld-2":   "folder_dyld",
		"r-lc-1":     "lc",
		"r-lc-2":     "folder_lc",
	}
	for id, wantVar := range want {
		var got string
		testutil.FailErr(t, "query backfilled variable "+id, upgraded.QueryRowContext(ctx, `SELECT variable FROM project_roots WHERE id = ?`, id).Scan(&got))
		if got != wantVar {
			t.Fatalf("root %s variable = %q, want %q", id, got, wantVar)
		}
	}
}
