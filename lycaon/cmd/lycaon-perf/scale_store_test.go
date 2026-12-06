package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCountOwnedRowsFollowsCascadingKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	store := testdbfixture.OpenPath(t, path)
	for _, project := range []string{"owned", "other"} {
		testdbseed.InsertProjectRootWithID(t, store, project, project+"-root", filepath.Join(t.TempDir(), project))
	}
	for _, statement := range []string{
		`INSERT INTO source_files (id, project_id, entry_kind, created_ts) VALUES ('f1', 'owned', 'file', 'now'), ('f2', 'owned', 'file', 'now'), ('f3', 'other', 'file', 'now')`,
		`INSERT INTO source_versions (id, file_id, project_id, root_id, path, state, content_sha256, byte_size, capture_state, capture_quality, created_ts, seq)
VALUES ('v1', 'f1', 'owned', 'owned-root', 'a', 'content', 'aa', 1, 'metadata_only', 'exact', 'now', 1)`,
	} {
		_, err := store.ExecContext(t.Context(), statement)
		testutil.FailErr(t, "seed rows", err)
	}
	testutil.FailErr(t, "close store", store.Close())
	owned, err := countOwnedRows(t.Context(), path, "owned")
	testutil.FailErr(t, "count owned rows", err)
	// The project row, its attached root and outside namespace root, two files and one version.
	if owned != 6 {
		t.Fatalf("owned rows = %d, want 6", owned)
	}
}

func TestReleasedCorpusTakesAnInventoryOfEverySize(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config")
	corpus, err := newestReleasedCorpus(filepath.Join("..", "..", corpusRoot))
	testutil.FailErr(t, "find released corpus", err)
	if strings.Contains(filepath.Base(corpus), "-") {
		t.Fatalf("newest released corpus = %s, a release candidate", corpus)
	}
	testutil.FailErr(t, "materialize corpus", materializeCorpus(corpus, config))
	store := filepath.Join(config, "store.db")
	before, err := readStoreShape(t.Context(), store)
	testutil.FailErr(t, "read shape", err)
	const files = 1_300
	testutil.FailErr(t, "seed inventory", seedReleasedInventory(t.Context(), store, files))
	database, err := openFixtureStore(store)
	testutil.FailErr(t, "open store", err)
	defer func() { _ = database.Close() }()
	var entries, chunks, snapshotFiles int
	testutil.FailErr(t, "count entries", database.QueryRowContext(t.Context(),
		`SELECT count(*) FROM source_manifest_entries WHERE root_path = ?`, releasedRoot).Scan(&entries))
	testutil.FailErr(t, "count chunks", database.QueryRowContext(t.Context(),
		`SELECT count(*), max(file_count) FROM source_snapshot_chunks c JOIN source_snapshots s ON s.id = c.snapshot_id WHERE s.roots_key = ?`, releasedRoot).Scan(&chunks, &snapshotFiles))
	if entries != files || snapshotFiles != files || chunks < 200 || chunks > 256 {
		t.Fatalf("entries=%d snapshot files=%d chunks=%d", entries, snapshotFiles, chunks)
	}
	after, err := readStoreShape(t.Context(), store)
	testutil.FailErr(t, "read shape", err)
	if after.pages <= before.pages {
		t.Fatalf("store pages %d did not grow from %d", after.pages, before.pages)
	}
}

func TestRecordProjectHistoryPreservesEngineAppVersion(t *testing.T) {
	configDir := t.TempDir()
	storePath := filepath.Join(configDir, "store.db")
	store := testdbfixture.OpenPath(t, storePath)
	testdbseed.InsertProjectRootWithID(t, store, "proj-ver", "root-ver", filepath.Join(t.TempDir(), "proj"))
	testdbseed.InsertSession(t, store, "sess-ver", "proj-ver", "build")
	const releaseVersion = "1.1.0-test.1"
	testutil.FailErr(t, "stamp release version", db.RecordAppVersionTransition(t.Context(), store, releaseVersion, "", false))
	testutil.FailErr(t, "close seeded store", store.Shutdown(t.Context()))

	testutil.FailErr(t, "record history", recordProjectHistory(t.Context(), configDir, "proj-ver", "sess-ver", 3))

	raw, err := openFixtureStore(storePath)
	testutil.FailErr(t, "reopen fixture store", err)
	defer func() { _ = raw.Close() }()
	got, found, err := db.ReadAppVersion(t.Context(), raw)
	testutil.FailErr(t, "read app_version", err)
	if !found || got != releaseVersion {
		t.Fatalf("app_version = %q (found=%v), want %q", got, found, releaseVersion)
	}
	if prev, pending, err := db.ReadBootPreviousAppVersion(t.Context(), raw); err != nil {
		t.Fatalf("read boot_previous_app_version: %v", err)
	} else if pending {
		t.Fatalf("boot_previous_app_version unexpectedly set to %q", prev)
	}
}
