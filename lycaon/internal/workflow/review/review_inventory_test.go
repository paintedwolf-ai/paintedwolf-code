package review_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflow "github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

func startInventoryReview(t *testing.T) *workflow.RunManager {
	t.Helper()
	mgr, _, _, _ := testManagerWithRegistry(t)
	startInventoryReviewOn(t, mgr)
	return mgr
}

func startInventoryReviewOn(t *testing.T, mgr *workflow.RunManager) *api.WorkflowRun {
	t.Helper()
	manifest := reviewLoopTestManifest()
	manifest.PhaseDefs[0].ActivityLabel = "Reviewing inventory"
	manifest.PhaseDefs[1].ActivityLabel = "Done"
	def := manifest.PhaseDefs[0].ReviewLoop
	def.RequireInventoryAccounted = true
	def.VerdictSchema = map[string]string{"verdict": "SELECTED", "claims": "claims", "set_asides": "set_asides"}
	def.ClaimStatuses = map[string]workflowdef.ClaimClass{"held": workflowdef.ClaimHeld}
	raw, err := workflowdef.MarshalManifestYAML(manifest)
	testutil.FailErr(t, "marshal inventory policy", err)
	manifest, err = workflowdef.ParseManifestYAML([]byte(raw))
	testutil.FailErr(t, "parse inventory policy", err)
	if !manifest.PhaseDefs[0].ReviewLoop.RequireInventoryAccounted {
		t.Fatal("inventory requirement lost during manifest round trip")
	}
	mgr.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"rltest@1.0.0": manifest})
	run, err := startRun(t.Context(), mgr, "sess-1", "rltest", "1.0.0")
	testutil.FailErr(t, "start review", err)
	return run
}

func TestReviewInventoryWaitsForScansAndAcceptsEmptyInventory(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scans    []api.CodeScan
		terminal bool
	}{
		{name: "running scan", scans: []api.CodeScan{{ID: "running", Status: api.CodeScanStatusRunning}}},
		{name: "clean scan", scans: []api.CodeScan{{ID: "clean", Status: api.CodeScanStatusComplete}}, terminal: true},
		{name: "no scans", terminal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr := startInventoryReview(t)
			mgr.Coverage.Inventory = fakeInventory{run: tc.scans}
			out, err := mgr.Verdicts.RecordReviewLoopVerdict(t.Context(), "sess-1", map[string]string{
				"verdict": "SELECTED", "claims": "[]", "set_asides": "[]",
			}, nil, nil)
			testutil.FailErr(t, "record inventory verdict", err)
			if out.Terminal != tc.terminal || (out.InventoryIssue == nil) != tc.terminal {
				t.Fatalf("outcome = %+v, want terminal=%v", out, tc.terminal)
			}
		})
	}
}
