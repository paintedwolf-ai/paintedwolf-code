package sourcesnapshot

import (
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
)

func countRows(t *testing.T, store *Store, query string) int {
	t.Helper()
	var count int
	testutil.FailErr(t, "count rows", store.db.QueryRowContext(t.Context(), query).Scan(&count))
	return count
}

// Releasing a root drops its references; maintenance reclaims the unshared chunks.
func TestReleaseRootsGivesUpSnapshotsAndTheirManifests(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	writeSource(t, root, "a.txt", "hello\n")
	writeSource(t, root, "b.txt", "world\n")

	snapshot, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
	testutil.FailErr(t, "publish snapshot", err)

	if countRows(t, store, `SELECT COUNT(*) FROM source_snapshots`) == 0 {
		t.Fatal("publish recorded no snapshot")
	}
	if countRows(t, store, `SELECT COUNT(*) FROM source_manifest_entries`) == 0 {
		t.Fatal("publish recorded no manifest entries")
	}

	ctx, scope := db.WithReadScope(t.Context())
	defer scope.Close()
	_, err = store.Get(ctx, snapshot.ID)
	testutil.FailErr(t, "read snapshot before release", err)

	testutil.FailErr(t, "release roots", store.ReleaseRoots(t.Context(), []Root{{Path: root}}))
	if got := countRows(t, store, `SELECT COUNT(*) FROM source_snapshot_heads`); got != 0 {
		t.Fatalf("heads after release = %d want 0", got)
	}
	_, err = store.Sweep(t.Context(), time.Now().Add(-Retention))
	testutil.FailErr(t, "sweep released manifests", err)

	for _, check := range []struct {
		what  string
		query string
	}{
		{"snapshots", `SELECT COUNT(*) FROM source_snapshots`},
		{"snapshot heads", `SELECT COUNT(*) FROM source_snapshot_heads`},
		{"manifests", `SELECT COUNT(*) FROM source_manifests`},
		{"manifest layout", `SELECT COUNT(*) FROM source_manifest_layout`},
		{"manifest chunks", `SELECT COUNT(*) FROM source_manifest_chunks`},
		{"manifest entries", `SELECT COUNT(*) FROM source_manifest_entries`},
	} {
		if got := countRows(t, store, check.query); got != 0 {
			t.Fatalf("%s after release = %d want 0", check.what, got)
		}
	}
	// A statement that already saw the snapshot can still resolve its files.
	for path, content := range map[string]string{"a.txt": "hello\n", "b.txt": "world\n"} {
		entry, found, err := store.Lookup(ctx, snapshot.ID, root, path)
		testutil.FailErr(t, "look up file after sweep", err)
		if !found {
			t.Fatalf("pinned manifest lost %s", path)
		}
		digest, err := store.Digest(ctx, entry)
		testutil.FailErr(t, "read digest after sweep", err)
		if digest != textfile.StringSHA256(content) {
			t.Fatalf("%s has unexpected digest %s", path, digest)
		}
	}
	metadata, err := store.Get(ctx, snapshot.ID)
	testutil.FailErr(t, "read metadata after both lookups", err)
	if metadata.FileCount != 2 {
		t.Fatalf("pinned file count = %d", metadata.FileCount)
	}
	scope.Close()
	if _, err := store.Get(t.Context(), snapshot.ID); !errors.Is(err, ErrSnapshotNotFound) {
		t.Fatalf("new read after sweep returned %v", err)
	}
}

// Releasing one root leaves other roots' snapshots alone.
func TestReleaseRootsLeavesOtherRootsAlone(t *testing.T) {
	store := openSnapshotStore(t)
	kept := t.TempDir()
	gone := t.TempDir()
	writeSource(t, kept, "keep.txt", "keep\n")
	writeSource(t, gone, "drop.txt", "drop\n")

	keptSnap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: kept}}})
	testutil.FailErr(t, "publish kept", err)
	goneSnap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: gone}}})
	testutil.FailErr(t, "publish gone", err)

	before := countRows(t, store, `SELECT COUNT(*) FROM source_snapshots`)
	if before != 2 {
		t.Fatalf("snapshots = %d want 2", before)
	}

	testutil.FailErr(t, "release one root", store.ReleaseRoots(t.Context(), []Root{{Path: gone}}))

	if got := countRows(t, store, `SELECT COUNT(*) FROM source_snapshots`); got != 1 {
		t.Fatalf("snapshots after release = %d want 1", got)
	}
	if got := countRows(t, store, `SELECT COUNT(*) FROM source_snapshot_heads`); got != 1 {
		t.Fatalf("heads after release = %d want 1", got)
	}
	var remainingSnapID string
	testutil.FailErr(t, "query remaining snapshot", store.db.QueryRowContext(t.Context(), `SELECT id FROM source_snapshots`).Scan(&remainingSnapID))
	if remainingSnapID != keptSnap.ID || remainingSnapID == goneSnap.ID {
		t.Fatalf("remaining snapshot_id = %q, want kept %q (not gone %q)", remainingSnapID, keptSnap.ID, goneSnap.ID)
	}
	var headSnapID string
	testutil.FailErr(t, "query remaining head", store.db.QueryRowContext(t.Context(), `SELECT snapshot_id FROM source_snapshot_heads`).Scan(&headSnapID))
	if headSnapID != keptSnap.ID {
		t.Fatalf("remaining head snapshot_id = %q, want kept %q", headSnapID, keptSnap.ID)
	}
	_, err = store.Sweep(t.Context(), time.Now().Add(-Retention))
	testutil.FailErr(t, "sweep released manifests", err)
	var keptFileCount, goneFileCount int
	testutil.FailErr(t, "count keep.txt", store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_manifest_entries WHERE path = 'keep.txt'`).Scan(&keptFileCount))
	testutil.FailErr(t, "count drop.txt", store.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_manifest_entries WHERE path = 'drop.txt'`).Scan(&goneFileCount))
	if keptFileCount != 1 || goneFileCount != 0 {
		t.Fatalf("manifest entries after release: keep.txt=%d drop.txt=%d, want 1 and 0", keptFileCount, goneFileCount)
	}
}

func TestReleaseRootsIgnoresRootsItWasNeverGiven(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	writeSource(t, root, "a.txt", "hello\n")
	_, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
	testutil.FailErr(t, "publish snapshot", err)

	testutil.FailErr(t, "release nothing", store.ReleaseRoots(t.Context(), nil))
	if got := countRows(t, store, `SELECT COUNT(*) FROM source_snapshots`); got != 1 {
		t.Fatalf("snapshots = %d want 1", got)
	}
}

// Publication releases its staging; maintenance reclaims abandoned builds.
func TestPublishLeavesNoStagingBehind(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	writeSource(t, root, "a.txt", "hello\n")
	_, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
	testutil.FailErr(t, "publish snapshot", err)
	if got := countRows(t, store, `SELECT COUNT(*) FROM source_manifest_staging`); got != 0 {
		t.Fatalf("staging rows after publish = %d want 0", got)
	}
	_, err = store.db.ExecContext(t.Context(), `
		INSERT INTO source_manifest_staging (build_id, path, sha256, git_oid, identity, size, mode, modified_ns)
		VALUES ('deadbeef-1', 'stale.txt', '', '', 'stat', 1, 420, 0), ('ffffffff-1', 'stale.txt', '', '', 'stat', 1, 420, 0)`)
	testutil.FailErr(t, "plant an abandoned build", err)
	_, err = store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}})
	testutil.FailErr(t, "publish again", err)
	if got := countRows(t, store, `SELECT COUNT(*) FROM source_manifest_staging`); got != 2 {
		t.Fatalf("publication changed abandoned staging: %d rows", got)
	}
	_, err = store.Sweep(t.Context(), time.Now().Add(-Retention))
	testutil.FailErr(t, "collect abandoned staging", err)
	if got := countRows(t, store, `SELECT COUNT(*) FROM source_manifest_staging`); got != 0 {
		t.Fatalf("abandoned staging rows after sweep = %d want 0", got)
	}
}
