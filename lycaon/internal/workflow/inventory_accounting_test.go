package workflow

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

type workflowFakeInventory struct {
	scanbase.ScanCoordinator
	run []api.CodeScan
}

func (f workflowFakeInventory) RunScans(context.Context, string) ([]api.CodeScan, error) {
	return f.run, nil
}

func (f workflowFakeInventory) Scan(_ context.Context, id string) (*api.CodeScan, error) {
	for _, s := range f.run {
		if s.ID == id {
			return &s, nil
		}
	}
	return nil, nil
}

func (f workflowFakeInventory) Get(ctx context.Context, id string) (*api.CodeScan, error) {
	return f.Scan(ctx, id)
}

func TestInventoryPreviewChecksEveryLocation(t *testing.T) {
	selector := scanfindings.SetAside{Scanner: "sast", Paths: []string{"**/*_test.go"}}
	cases := []struct {
		name            string
		paths           []string
		selected, mixed bool
	}{
		{"fixture", []string{"internal/a_test.go"}, true, false},
		{"mixed", []string{"internal/a_test.go", "internal/live.go"}, false, true},
		{"locationless", nil, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			group := scanfindings.InventoryGroup{Scanner: "sast", Paths: tc.paths}
			if selector.Selects(group) != tc.selected || selectorPartlyMatches(selector, group) != tc.mixed {
				t.Fatal("selector preview misclassified complete location set")
			}
		})
	}
}

func startInventoryReview(t *testing.T) (*RunManager, *api.WorkflowRun, string) {
	t.Helper()
	mgr, _, blueprints, dir := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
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
	return mgr, run, dir
}

// Every defect in the model-authored candidate is labeled invalid; only a
// structurally valid candidate yields a draft account.
func TestCandidateAccountLabelsCandidateDefects(t *testing.T) {
	mgr, run, _ := startInventoryReview(t)
	manifest, err := mgr.Resolver.ForRun(t.Context(), run)
	testutil.FailErr(t, "manifest", err)
	phase, _ := manifest.PhaseByID(run.CurrentPhase)
	groups := []scanfindings.InventoryGroup{{ID: "group:a", Scanner: "secrets", Paths: []string{"src/a.go"}}}
	candidate := func(groupID string, setAsides []any) map[string]any {
		claim := map[string]any{"id": "c1", "title": "Assessed", "statement": "Observed evidence", "status": "held", "scan_group_ids": []any{groupID}}
		return map[string]any{"verdict": map[string]any{"verdict": "SELECTED", "claims": []any{claim}, "set_asides": setAsides}}
	}
	accounting := mgr.Inventory
	account, err := accounting.candidateAccount(t.Context(), run, *phase.ReviewLoop, candidate("group:a", []any{}), groups)
	testutil.FailErr(t, "valid candidate", err)
	if !account.Linked["group:a"] {
		t.Fatalf("valid candidate did not link its group: %+v", account)
	}
	for name, args := range map[string]map[string]any{
		"malformed arguments":  {"verdict": "not an object"},
		"undeclared decision":  {"verdict": map[string]any{"verdict": "UNDECLARED", "claims": []any{}, "set_asides": []any{}}},
		"reasonless set-aside": candidate("group:a", []any{map[string]any{"scan_group_ids": []any{"group:a"}}}),
		"unknown scan group":   candidate("group:missing", []any{}),
	} {
		if _, err := accounting.candidateAccount(t.Context(), run, *phase.ReviewLoop, args, groups); !errors.Is(err, errCandidateInvalid) {
			t.Errorf("%s: err = %v, want candidate defect", name, err)
		}
	}
}

// A reader's inventory and accounting describe the same scans: the revision one
// gives is the one the other takes, and findings the reader may not see are
// neither listed nor counted as covered.
func TestAccountingFollowsTheReadersInventory(t *testing.T) {
	mgr, _, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	scan := func(id, root string, paths ...string) api.CodeScan {
		s := api.CodeScan{ID: id, CanonicalPath: root, ScannerID: "sast", Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete}
		for _, path := range paths {
			s.Findings = append(s.Findings, findingstest.Finding("rule."+path, api.FindingLevelHigh, path, path, 1))
		}
		return s
	}
	mgr.Coverage.Inventory = workflowFakeInventory{run: []api.CodeScan{
		scan("scan-a", "/repo/a", "public.go", "private.go"), scan("scan-b", "/repo/b", "other.go"),
	}}
	notPrivate := func(rel string) bool { return rel != "private.go" }
	revisions := map[string]string{}
	for _, tc := range []struct {
		name                         string
		scope                        scanfindings.InventoryScope
		paths                        []string
		withheld, complete, subtotal bool
	}{
		{"every root", scanfindings.InventoryScope{}, []string{"other.go", "private.go", "public.go"}, false, true, false},
		{"one root", scanfindings.InventoryScope{RootPath: "/repo/a"}, []string{"private.go", "public.go"}, false, true, true},
		{"one root in part", scanfindings.InventoryScope{RootPath: "/repo/a", Readable: notPrivate}, []string{"public.go"}, true, false, true},
		{"nothing hidden in the root", scanfindings.InventoryScope{RootPath: "/repo/b", Readable: notPrivate}, []string{"other.go"}, false, true, true},
	} {
		inventory, settled, err := mgr.Inventory.RunInventory(t.Context(), run.SessionID, tc.scope)
		testutil.FailErr(t, tc.name+" inventory", err)
		if !settled || inventory.Withheld != tc.withheld {
			t.Errorf("%s: settled %v withheld %v, want withheld %v", tc.name, settled, inventory.Withheld, tc.withheld)
		}
		preview, err := mgr.Inventory.PreviewAccounting(t.Context(), run.SessionID, tc.scope, scanfindings.SetAside{}, inventory.Revision)
		testutil.FailErr(t, tc.name+" accounting", err)
		if len(preview.Groups) != len(tc.paths) || preview.Withheld != tc.withheld || preview.ScopeComplete != tc.complete || preview.IsSubtotal != tc.subtotal {
			t.Errorf("%s: %d groups withheld %v complete %v subtotal %v, want %+v", tc.name,
				len(preview.Groups), preview.Withheld, preview.ScopeComplete, preview.IsSubtotal, tc)
		}
		gotIDs := make([]string, 0, len(preview.Groups))
		for _, g := range preview.Groups {
			gotIDs = append(gotIDs, g.ID)
		}
		invGroups := scanfindings.InventoryGroups(scanfindings.InventoryFindings(inventory.Scans))
		wantIDs := make([]string, 0, len(invGroups))
		var paths []string
		for _, g := range invGroups {
			wantIDs = append(wantIDs, g.ID)
			paths = append(paths, g.Paths...)
		}
		slices.Sort(paths)
		if !slices.Equal(paths, tc.paths) {
			t.Errorf("%s: inventory paths = %v, want %v", tc.name, paths, tc.paths)
		}
		if !slices.Equal(gotIDs, wantIDs) {
			t.Errorf("%s: preview group IDs %v != inventory group IDs %v", tc.name, gotIDs, wantIDs)
		}
		if same, seen := revisions[inventory.Revision]; seen {
			t.Errorf("%s and %s share a revision but not their contents", tc.name, same)
		}
		revisions[inventory.Revision] = tc.name
		moved, err := mgr.Inventory.PreviewAccounting(t.Context(), run.SessionID, tc.scope, scanfindings.SetAside{}, "earlier")
		testutil.FailErr(t, tc.name+" accounting at an earlier revision", err)
		if preview.RevisionMoved || !moved.RevisionMoved || moved.Revision != inventory.Revision || len(moved.Groups) != len(tc.paths) {
			t.Errorf("%s: at its own revision moved %v, at an earlier one %+v", tc.name, preview.RevisionMoved, moved)
		}
	}
}

// The scan lists that an inventory refusal points to show every group, also one
// that the refusal had no room for.
func TestTheScanListsShowEveryUnaccountedGroup(t *testing.T) {
	mgr, run, dir := startInventoryReview(t)
	const total = 65
	findings := make([]api.SecurityFinding, 0, total)
	for i := range total {
		findings = append(findings, scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID:  "sast",
			RuleID:    fmt.Sprintf("rule-%03d", i),
			Level:     api.FindingLevelHigh,
			Locations: []api.SecurityFindingLocation{{URI: fmt.Sprintf("src/file_%03d.go", i), StartLine: i + 1}},
		}))
	}
	scans := []api.CodeScan{{ID: "scan-65", ScannerID: "sast", Status: api.CodeScanStatusComplete, Findings: findings}}
	ledger := workflowFakeInventory{run: scans}
	mgr.Coverage.Inventory = ledger

	groups := scanfindings.InventoryGroups(scanfindings.InventoryFindings(scans))
	if len(groups) != total {
		t.Fatalf("inventory groups = %d, want %d", len(groups), total)
	}
	omittedGroup := groups[64]

}
