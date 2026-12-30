package wiring

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	_ "modernc.org/sqlite"
)

// TestArchivedRunStateResume_100Database verifies that runs in the frozen
// v1.0.0 release store open at the current baseline and still resolve their definitions.
func TestArchivedRunStateResume_100Database(t *testing.T) {
	testArchivedRunStateResumeForRelease(t, "1.0.0")
}

// TestArchivedRunStateResume_101Database verifies the same for the frozen
// v1.0.1 release store.
func TestArchivedRunStateResume_101Database(t *testing.T) {
	testArchivedRunStateResumeForRelease(t, "1.0.1")
}

func testArchivedRunStateResumeForRelease(t *testing.T, releaseVersion string) {
	root := testutil.CheckoutRoot(t)
	corpusDB := filepath.Join(root, "lycaon", "testdata", "upgrade-corpus", releaseVersion, "store.db")
	_, statErr := os.Stat(corpusDB)
	testutil.FailErr(t, "locate released upgrade fixture", statErr)

	// Copy the frozen database into an isolated temp directory.
	tempDir := t.TempDir()
	targetDB := filepath.Join(tempDir, "store.db")

	srcFile, err := os.Open(corpusDB)
	testutil.FailErr(t, "open corpusDB", err)
	defer srcFile.Close()

	dstFile, err := os.Create(targetDB)
	testutil.FailErr(t, "create targetDB", err)

	_, err = io.Copy(dstFile, srcFile)
	testutil.FailErr(t, "copy store.db", err)
	testutil.FailErr(t, "close targetDB", dstFile.Close())

	ctx := context.Background()

	// Read runs from the frozen pre-upgrade database before running migrations.
	type runSummary struct {
		id      string
		wfID    string
		version string
		phase   string
		status  string
	}
	readRuns := func(dbPath string) []runSummary {
		rawDB, openErr := sql.Open("sqlite", dbPath)
		testutil.FailErr(t, "open "+dbPath, openErr)
		defer rawDB.Close()
		rows, qErr := rawDB.QueryContext(ctx, "SELECT id, workflow_id, workflow_version, current_phase, status FROM workflow_runs ORDER BY id")
		testutil.FailErr(t, "query workflow runs", qErr)
		defer rows.Close()
		var out []runSummary
		for rows.Next() {
			var s runSummary
			if scanErr := rows.Scan(&s.id, &s.wfID, &s.version, &s.phase, &s.status); scanErr != nil {
				t.Fatalf("scan row: %v", scanErr)
			}
			out = append(out, s)
		}
		testutil.FailErr(t, "rows.Err", rows.Err())
		return out
	}

	preUpgradeRuns := readRuns(targetDB)
	if len(preUpgradeRuns) == 0 {
		t.Fatalf("expected at least one workflow run in frozen %s store.db", releaseVersion)
	}

	err = db.UpgradeStaged(ctx, targetDB)
	testutil.FailErr(t, "upgrade staged frozen "+releaseVersion+" store", err)

	// The store lands on the current revision.
	database, err := sql.Open("sqlite", targetDB)
	testutil.FailErr(t, "open upgraded "+releaseVersion+" database", err)
	defer database.Close()

	version, err := db.ReadUserVersion(ctx, database)
	testutil.FailErr(t, "read upgraded user_version", err)
	if version != db.SchemaVersion {
		t.Fatalf("upgraded user_version = %d, want %d", version, db.SchemaVersion)
	}

	// Every preserved run must resolve to a live or sealed definition in the stock
	// catalog, so the upgraded store's runs remain resumable.
	catalog, err := extpacks.ResolveStockCatalog(ctx, nil)
	testutil.FailErr(t, "resolve stock catalog", err)
	manifests, _, err := workflowdef.LoadManifestsFromCatalog(catalog)
	testutil.FailErr(t, "load catalog manifests", err)

	// Initialize SQLStore on top of the upgraded database and verify every
	// pre-upgrade run preserved its workflow ID, version, phase, and status.
	sqlStore := workflowpersistence.New(database)

	var upgradedCount int
	testutil.FailErr(t, "count upgraded runs", database.QueryRowContext(ctx, "SELECT COUNT(*) FROM workflow_runs").Scan(&upgradedCount))
	if upgradedCount != len(preUpgradeRuns) {
		t.Fatalf("upgraded workflow_runs count = %d, want %d", upgradedCount, len(preUpgradeRuns))
	}

	for _, s := range preUpgradeRuns {
		// Preserved runs have workflow version 1.0.0 (independent of app release version)
		if s.version != "1.0.0" {
			t.Errorf("run %s has pre-upgrade workflow version %s, want 1.0.0", s.id, s.version)
		}

		// Read run state through RunStore and compare with pre-upgrade snapshot.
		run, err := sqlStore.Runs.Get(ctx, s.id)
		testutil.FailErr(t, "sqlStore.Get("+s.id+")", err)
		if run.WorkflowID != s.wfID {
			t.Errorf("run %s workflowID = %s, want %s", s.id, run.WorkflowID, s.wfID)
		}
		if run.WorkflowVersion != s.version {
			t.Errorf("run %s workflowVersion = %s, want %s", s.id, run.WorkflowVersion, s.version)
		}
		if run.CurrentPhase != s.phase {
			t.Errorf("run %s currentPhase = %s, want %s", s.id, run.CurrentPhase, s.phase)
		}
		if string(run.Status) != s.status {
			t.Errorf("run %s status = %s, want %s", s.id, run.Status, s.status)
		}

		key := workflowdef.ManifestKey(run.WorkflowID, run.WorkflowVersion)
		if _, ok := manifests[key]; !ok {
			t.Errorf("run %s pins %s, which the catalog no longer defines", run.ID, key)
		}
	}
}
