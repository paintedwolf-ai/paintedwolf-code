package scan

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func releaseScans(t *testing.T, store *SQLStore, ids ...string) {
	t.Helper()
	for _, id := range ids {
		testutil.FailErr(t, "release "+id, store.tx.queries.ReleaseFiles(t.Context(), db.ReleasedScan, id))
	}
}

func TestReconcileSpillsRefusesSymlinkedSpillDirAndUnrelatedEntries(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "spill-reconcile.db")
	store := NewSQLStore(rawDB)

	dataDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideSub := filepath.Join(outsideDir, "important-folder")
	testutil.FailErr(t, "mkdir outsideSub", os.MkdirAll(outsideSub, 0o755))
	outsideFile := filepath.Join(outsideSub, "keep.txt")
	testutil.FailErr(t, "write outsideFile", os.WriteFile(outsideFile, []byte("precious"), 0o600))

	// Symlinked scan-results directory pointing outside dataDir.
	projSymlink := filepath.Join(dataDir, project.HostProjectsDirName, "proj-link")
	testutil.FailErr(t, "mkdir proj-link", os.MkdirAll(projSymlink, 0o755))
	testutil.FailErr(t, "symlink scan-results", os.Symlink(outsideDir, filepath.Join(projSymlink, ScanResultSpillDir)))

	// Real scan-results directory containing an orphan spill file, an empty
	// orphan scan directory, a known chunks orphan scan directory, and an
	// unrelated directory with unknown content.
	projReal := filepath.Join(dataDir, project.HostProjectsDirName, "proj-real", ScanResultSpillDir)
	testutil.FailErr(t, "mkdir proj-real", os.MkdirAll(projReal, 0o755))
	orphanJSON := filepath.Join(projReal, "orphan-scan.json")
	testutil.FailErr(t, "write orphan json", os.WriteFile(orphanJSON, []byte(`{}`), 0o600))
	emptyOrphanDir := filepath.Join(projReal, "orphan-empty-scan")
	testutil.FailErr(t, "mkdir empty orphan dir", os.MkdirAll(emptyOrphanDir, 0o755))
	chunksOrphanDir := filepath.Join(projReal, "orphan-chunks-scan", "chunks")
	testutil.FailErr(t, "mkdir chunks orphan dir", os.MkdirAll(chunksOrphanDir, 0o755))
	unrelatedDir := filepath.Join(projReal, "unrelated-dir")
	testutil.FailErr(t, "mkdir unrelated dir", os.MkdirAll(unrelatedDir, 0o755))
	unrelatedFile := filepath.Join(unrelatedDir, "notes.txt")
	testutil.FailErr(t, "write unrelated file", os.WriteFile(unrelatedFile, []byte("keep"), 0o600))

	releaseScans(t, store, "orphan-scan", "orphan-empty-scan", "orphan-chunks-scan", "unrelated-dir", "important-folder")
	removed, err := ReconcileSpills(ctx, dataDir, store)
	testutil.FailErr(t, "ReconcileSpills", err)
	if removed != 3 {
		t.Fatalf("ReconcileSpills removed = %d, want 3", removed)
	}

	// Unrelated folder behind symlinked scan-results must NEVER be deleted.
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("symlinked scan-results deleted unrelated outside file: %v", err)
	}
	// Unrelated folder inside real scan-results must NOT be deleted (contains unknown content).
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("ReconcileSpills deleted unrelated directory inside scan-results: %v", err)
	}
	// Orphan scan JSON spill file, empty orphan dir, and known chunks orphan dir SHOULD be removed.
	for _, gone := range []string{orphanJSON, emptyOrphanDir, filepath.Dir(chunksOrphanDir)} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s removed, stat err = %v", filepath.Base(gone), err)
		}
	}
}

func TestReconcileSpillsRemovesOnlyRecognizedChunkAndStagingDirs(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "spill-reconcile-dirs.db")
	store := NewSQLStore(rawDB)

	dataDir := t.TempDir()
	projReal := filepath.Join(dataDir, project.HostProjectsDirName, "proj-real", ScanResultSpillDir)
	testutil.FailErr(t, "mkdir proj-real", os.MkdirAll(projReal, 0o755))

	// Orphan scan dirs containing known spill subdirectories should be removed.
	chunksV2Orphan := filepath.Join(projReal, "orphan-chunks-v2", "chunks-v2")
	testutil.FailErr(t, "mkdir chunks-v2 orphan", os.MkdirAll(chunksV2Orphan, 0o755))
	testutil.FailErr(t, "write chunks-v2 file", os.WriteFile(filepath.Join(chunksV2Orphan, "0.json"), []byte(`{}`), 0o600))

	legacyChunksOrphan := filepath.Join(projReal, "orphan-legacy-chunks", "chunks")
	testutil.FailErr(t, "mkdir legacy chunks orphan", os.MkdirAll(legacyChunksOrphan, 0o755))

	baseDirOrphan := filepath.Join(projReal, "orphan-base-dir", "base-12345")
	testutil.FailErr(t, "mkdir base-* orphan", os.MkdirAll(baseDirOrphan, 0o755))

	// Folders containing plain files that share spill names/prefixes must NOT be deleted.
	baseFileDir := filepath.Join(projReal, "foreign-base-file")
	testutil.FailErr(t, "mkdir foreign-base-file", os.MkdirAll(baseFileDir, 0o755))
	baseNotesFile := filepath.Join(baseFileDir, "base-notes.txt")
	testutil.FailErr(t, "write base-notes.txt", os.WriteFile(baseNotesFile, []byte("keep"), 0o600))

	chunksFileDir := filepath.Join(projReal, "foreign-chunks-file")
	testutil.FailErr(t, "mkdir foreign-chunks-file", os.MkdirAll(chunksFileDir, 0o755))
	chunksV2File := filepath.Join(chunksFileDir, "chunks-v2")
	testutil.FailErr(t, "write chunks-v2 plain file", os.WriteFile(chunksV2File, []byte("keep"), 0o600))

	mixedDir := filepath.Join(projReal, "mixed-foreign-file")
	testutil.FailErr(t, "mkdir mixed-foreign-file", os.MkdirAll(filepath.Join(mixedDir, "chunks-v2"), 0o755))
	mixedForeignFile := filepath.Join(mixedDir, "base-notes.txt")
	testutil.FailErr(t, "write mixed base-notes.txt", os.WriteFile(mixedForeignFile, []byte("keep"), 0o600))

	unknown := filepath.Join(projReal, "foreign-folder", "notes")
	baseNamedForeign := filepath.Join(projReal, "foreign-base-dir", "base-custom")
	mixed := filepath.Join(projReal, "mixed-folder")
	keptFiles := []string{baseNotesFile, chunksV2File, mixedForeignFile}
	for _, dir := range []string{unknown, baseNamedForeign, filepath.Join(mixed, "notes"), filepath.Join(mixed, "chunks-v2")} {
		testutil.FailErr(t, "create retained directory", os.MkdirAll(dir, 0o755))
		file := filepath.Join(dir, "0.json")
		testutil.FailErr(t, "write retained content", os.WriteFile(file, []byte("keep"), 0o600))
		keptFiles = append(keptFiles, file)
	}

	releaseScans(t, store, "orphan-chunks-v2", "orphan-legacy-chunks", "orphan-base-dir", "foreign-base-file", "foreign-chunks-file",
		"mixed-foreign-file", "foreign-folder", "foreign-base-dir", "mixed-folder")
	removed, err := ReconcileSpills(ctx, dataDir, store)
	testutil.FailErr(t, "ReconcileSpills", err)
	if removed != 3 {
		t.Errorf("ReconcileSpills removed = %d, want 3", removed)
	}

	for _, gone := range []string{filepath.Dir(chunksV2Orphan), filepath.Dir(legacyChunksOrphan), filepath.Dir(baseDirOrphan)} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected %s removed, stat err = %v", filepath.Base(gone), err)
		}
	}
	for _, kept := range keptFiles {
		if contents, err := os.ReadFile(kept); err != nil || string(contents) != "keep" {
			t.Errorf("expected plain file %s preserved, got %q, err = %v", kept, contents, err)
		}
	}
}

func TestReconcileSpillsKeepsRunningScanInPathKeyedDirAndPrunesWhenEnded(t *testing.T) {
	ctx := t.Context()
	rawDB := testdbfixture.Open(t, "spill-reconcile-path-keyed.db")
	store := NewSQLStore(rawDB)
	dataDir := t.TempDir()

	liveWorkspace := t.TempDir()
	orphanWorkspace := t.TempDir()
	liveJob := api.CodeScan{
		ID:            "scan-running-path-keyed",
		CanonicalPath: liveWorkspace,
		ScannerID:     "scanner-a",
		Status:        api.CodeScanStatusRunning,
		ScanClaim:     api.ScanClaim{ClaimToken: "claim-1"},
	}
	testutil.FailErr(t, "insert running scan", store.Runs.Insert(ctx, liveJob, nil, ""))

	liveRoot := project.PathKeyedHostDataDir(dataDir, liveWorkspace)
	livePart := filepath.Join(liveRoot, ScanResultSpillDir, liveJob.ID, ScanChunkSpillDir, "0.json")
	testutil.FailErr(t, "mkdir live part", os.MkdirAll(filepath.Dir(livePart), 0o755))
	testutil.FailErr(t, "write live part", os.WriteFile(livePart, []byte(`{"chunk":0}`), 0o600))

	orphanRoot := project.PathKeyedHostDataDir(dataDir, orphanWorkspace)
	orphanPart := filepath.Join(orphanRoot, ScanResultSpillDir, "scan-gone", ScanChunkSpillDir, "0.json")
	testutil.FailErr(t, "mkdir orphan part", os.MkdirAll(filepath.Dir(orphanPart), 0o755))
	testutil.FailErr(t, "write orphan part", os.WriteFile(orphanPart, []byte(`{"chunk":0}`), 0o600))

	// Host storage reconciliation runs first with only registered project IDs
	// and must not delete path-keyed scan directories.
	removedHost, err := project.ReconcileHostStorage(dataDir, nil)
	testutil.FailErr(t, "ReconcileHostStorage", err)
	if removedHost != 0 {
		t.Fatalf("ReconcileHostStorage removed = %d, want 0", removedHost)
	}

	releaseScans(t, store, "scan-gone")
	removedSpills, err := ReconcileSpills(ctx, dataDir, store)
	testutil.FailErr(t, "ReconcileSpills", err)
	if removedSpills != 1 {
		t.Fatalf("ReconcileSpills removed = %d, want 1", removedSpills)
	}
	if _, err := os.Stat(livePart); err != nil {
		t.Fatalf("running scan part was removed: %v", err)
	}
	if _, err := os.Stat(orphanRoot); !os.IsNotExist(err) {
		t.Fatalf("empty orphan path-keyed dir survived: %v", err)
	}
}
