package app

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// These recoveries can launch turns and require the completed service graph.
var requiredServePhaseRecovery = map[string]string{
	"workflow-verdicts":       "a recovered verdict can auto-advance a workflow",
	"workflow-review-repairs": "a replayed repair can pause a run and hold its workers",
	"prompt-submissions":      "a recovered submission launches a coordinator turn",
	"worker-merge-applies":    "resuming a merge can close out worker work",
}

// settledBeforeSaves are the recoveries that decide whether a project is in use.
var settledBeforeSaves = map[string]string{
	"session-turns":        "a chat that crashed in a turn is still stored as busy",
	"worker-merge-applies": "a merge that crashed left its project half written",
}

// The built registry holds both entry shapes and keeps turn-launching
// recovery in the serve phase. Running both phases again on the settled store
// reports every entry.
func TestBuiltRecoveryRegistryShape(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "Build failed", err)
	t.Cleanup(func() { _ = app.Close() })

	kinds := map[bootrecovery.Kind]int{}
	phase := map[string]bootrecovery.Phase{}
	place := map[string]int{}
	for _, p := range []bootrecovery.Phase{bootrecovery.PhaseBuild, bootrecovery.PhaseServe} {
		report, err := app.recovery.Run(t.Context(), p)
		testutil.FailErr(t, "run recovery phase "+string(p), err)
		testutil.FailErr(t, "settle recovery phase "+string(p), report.Err())
		for _, outcome := range report.Outcomes {
			kinds[outcome.Kind]++
			phase[outcome.Name] = outcome.Phase
			place[outcome.Name] = len(place) + 1
		}
	}

	t.Run("both entry kinds", func(t *testing.T) {
		if kinds[bootrecovery.KindJournal] == 0 || kinds[bootrecovery.KindReconcile] == 0 {
			t.Fatalf("entry kinds = %v, want journal and reconcile entries", kinds)
		}
	})
	t.Run("saves once their projects are settled", func(t *testing.T) {
		for name, why := range settledBeforeSaves {
			if place[name] == 0 || place[name] > place["project-promotions"] {
				t.Errorf("%q runs at %d and the saves at %d: %s", name, place[name], place["project-promotions"], why)
			}
		}
	})
	t.Run("turn-launching recovery in the serve phase", func(t *testing.T) {
		for name, why := range requiredServePhaseRecovery {
			got, registered := phase[name]
			if !registered {
				t.Fatalf("recovery entry %q is not registered; %s", name, why)
			}
			if got != bootrecovery.PhaseServe {
				t.Fatalf("recovery entry %q runs in %s, want %s: %s", name, got, bootrecovery.PhaseServe, why)
			}
		}
	})
}

func TestWorkflowScanInventoryDelegatesToReadStore(t *testing.T) {
	database := testdbfixture.Open(t, "workflow-scan-inv.db")
	testdbseed.InsertWorkflowRun(t, database, "run-1", "session-1", testdbseed.DefaultProjectID)
	testdbseed.InsertWorkflowRun(t, database, "run-2", "session-2", testdbseed.DefaultProjectID)
	store := scan.NewSQLStore(database)
	inv := workflowScanInventory{store: store}
	ctx := t.Context()

	now := time.Now().UTC()
	for _, sc := range []wire.CodeScan{
		{ID: "scan-r1-a", WorkflowRunID: "run-1", CanonicalPath: "/tmp/p1", ScannerID: "opengrep", Categories: []wire.ScanCategory{wire.ScanCategorySAST}, Status: wire.CodeScanStatusComplete, CreatedAt: now},
		{ID: "scan-r1-b", WorkflowRunID: "run-1", CanonicalPath: "/tmp/p1", ScannerID: "gitleaks", Categories: []wire.ScanCategory{wire.ScanCategorySecret}, Status: wire.CodeScanStatusComplete, CreatedAt: now.Add(time.Second)},
		{ID: "scan-r2-a", WorkflowRunID: "run-2", CanonicalPath: "/tmp/p1", ScannerID: "opengrep", Categories: []wire.ScanCategory{wire.ScanCategorySAST}, Status: wire.CodeScanStatusComplete, CreatedAt: now.Add(2 * time.Second)},
	} {
		testutil.FailErr(t, "insert "+sc.ID, store.Runs.Insert(ctx, sc, nil, ""))
	}

	run1Scans, err := inv.RunScans(ctx, "run-1")
	testutil.FailErr(t, "RunScans run-1", err)
	gotRun1 := map[string]bool{}
	for _, sc := range run1Scans {
		gotRun1[sc.ID] = true
	}
	if len(run1Scans) != 2 || !gotRun1["scan-r1-a"] || !gotRun1["scan-r1-b"] || gotRun1["scan-r2-a"] {
		t.Fatalf("RunScans(run-1) = %+v, want exact {scan-r1-a, scan-r1-b}", run1Scans)
	}

	run2Scans, err := inv.RunScans(ctx, "run-2")
	testutil.FailErr(t, "RunScans run-2", err)
	if len(run2Scans) != 1 || run2Scans[0].ID != "scan-r2-a" {
		t.Fatalf("RunScans(run-2) = %+v, want [scan-r2-a]", run2Scans)
	}

	scans, err := inv.RunScans(ctx, "run-missing")
	testutil.FailErr(t, "RunScans missing", err)
	if len(scans) != 0 {
		t.Fatalf("RunScans(run-missing) = %v, want empty", scans)
	}

	found, err := inv.Scan(ctx, "scan-r1-a")
	testutil.FailErr(t, "Scan scan-r1-a", err)
	if found == nil || found.ID != "scan-r1-a" || found.WorkflowRunID != "run-1" {
		t.Fatalf("Scan(scan-r1-a) = %+v, want scan-r1-a bound to run-1", found)
	}

	rec, err := inv.Scan(ctx, "scan-missing")
	testutil.FailErr(t, "Scan missing", err)
	if rec != nil {
		t.Fatalf("Scan(scan-missing) = %v, want nil", rec)
	}
	testutil.FailErr(t, "restoreWorkerDrafts empty builder", restoreWorkerDrafts(&serveBuilder{}, ctx))
}
