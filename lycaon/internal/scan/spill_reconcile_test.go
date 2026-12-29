package scan

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
)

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

	// Real scan-results directory containing an orphan spill file, an unrelated
	// subdirectory, and an unrelated file.
	projReal := filepath.Join(dataDir, project.HostProjectsDirName, "proj-real", ScanResultSpillDir)
	testutil.FailErr(t, "mkdir proj-real", os.MkdirAll(projReal, 0o755))
	orphanJSON := filepath.Join(projReal, "orphan-scan.json")
	testutil.FailErr(t, "write orphan json", os.WriteFile(orphanJSON, []byte(`{}`), 0o600))
	unrelatedDir := filepath.Join(projReal, "unrelated-dir")
	testutil.FailErr(t, "mkdir unrelated dir", os.MkdirAll(unrelatedDir, 0o755))
	unrelatedFile := filepath.Join(unrelatedDir, "notes.txt")
	testutil.FailErr(t, "write unrelated file", os.WriteFile(unrelatedFile, []byte("keep"), 0o600))

	_, _ = ReconcileSpills(ctx, dataDir, store)

	// Unrelated folder behind symlinked scan-results must NEVER be deleted.
	if _, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("symlinked scan-results deleted unrelated outside file: %v", err)
	}
	// Unrelated folder inside real scan-results must NOT be deleted (not a known scan artifact).
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("ReconcileSpills deleted unrelated directory inside scan-results: %v", err)
	}
	// Orphan scan JSON spill file SHOULD be removed.
	if _, err := os.Stat(orphanJSON); !os.IsNotExist(err) {
		t.Fatalf("expected orphan spill JSON removed, stat err = %v", err)
	}
}
