package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

type workflowFakeInventory struct {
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

func TestInventoryAccountingRequiresBoundScansAndPreservesRevision(t *testing.T) {
	mgr, _, blueprints, _ := testManager(t)
	setTestRegistry(t, mgr, blueprints, conditionstest.Dependencies())
	run := startReviewLoopRun(t.Context(), t, mgr)
	scans := []api.CodeScan{{ID: "scan", ScannerID: "sast", Status: api.CodeScanStatusComplete, Findings: []api.SecurityFinding{scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{DriverID: "sast", RuleID: "rule", Level: api.FindingLevelHigh})}}}
	mgr.Coverage.Inventory = workflowFakeInventory{run: scans}
	raw, err := mgr.Inventory.QueryWorkflowInventory(t.Context(), run.SessionID, map[string]any{"scan_ids": []string{"scan"}, "view": "accounting"})
	testutil.FailErr(t, "query accounting", err)
	var got struct {
		Revision    string `json:"inventory_revision"`
		Unaccounted int    `json:"unaccounted_groups"`
		Candidate   string `json:"candidate_state"`
	}
	testutil.FailErr(t, "decode accounting", json.Unmarshal([]byte(raw), &got))
	revision, err := scanfindings.InventoryRevision(scans)
	testutil.FailErr(t, "inventory revision", err)
	if got.Revision != revision || got.Unaccounted != 1 || got.Candidate != "absent" {
		t.Fatalf("incorrect accounting: %s", raw)
	}
	for _, args := range []map[string]any{
		{"scan_ids": []any{"unbound"}},
		{"scan_ids": []any{"scan"}, "inventory_revision": "stale"},
		{"scan_ids": []any{"scan"}, "path": "subset.go"},
	} {
		if _, err := mgr.Inventory.QueryWorkflowInventory(t.Context(), run.SessionID, args); err == nil {
			t.Fatalf("accepted invalid inventory query: %+v", args)
		}
	}
	_, err = mgr.Inventory.QueryWorkflowInventory(t.Context(), "session-without-run", map[string]any{"scan_ids": []string{"scan"}, "view": "accounting"})
	if reject := toolrejection.AsToolReject(err); reject == nil || reject.Code != policycode.ScanQueryAccountingInactive {
		t.Fatalf("accounting outside a run = %v", err)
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
		rows                         int
		withheld, complete, subtotal bool
	}{
		{"every root", scanfindings.InventoryScope{}, 3, false, true, false},
		{"one root", scanfindings.InventoryScope{RootPath: "/repo/a"}, 2, false, true, true},
		{"one root in part", scanfindings.InventoryScope{RootPath: "/repo/a", Readable: notPrivate}, 1, true, false, true},
		{"nothing hidden in the root", scanfindings.InventoryScope{RootPath: "/repo/b", Readable: notPrivate}, 1, false, true, true},
	} {
		inventory, settled, err := mgr.Inventory.RunInventory(t.Context(), run.SessionID, tc.scope)
		testutil.FailErr(t, tc.name+" inventory", err)
		if !settled || inventory.Withheld != tc.withheld {
			t.Errorf("%s: settled %v withheld %v, want withheld %v", tc.name, settled, inventory.Withheld, tc.withheld)
		}
		preview, err := mgr.Inventory.PreviewAccounting(t.Context(), run.SessionID, tc.scope, scanfindings.SetAside{}, inventory.Revision)
		testutil.FailErr(t, tc.name+" accounting", err)
		if len(preview.Groups) != tc.rows || preview.Withheld != tc.withheld || preview.ScopeComplete != tc.complete || preview.IsSubtotal != tc.subtotal {
			t.Errorf("%s: %d groups withheld %v complete %v subtotal %v, want %+v", tc.name,
				len(preview.Groups), preview.Withheld, preview.ScopeComplete, preview.IsSubtotal, tc)
		}
		if same, seen := revisions[inventory.Revision]; seen {
			t.Errorf("%s and %s share a revision but not their contents", tc.name, same)
		}
		revisions[inventory.Revision] = tc.name
		moved, err := mgr.Inventory.PreviewAccounting(t.Context(), run.SessionID, tc.scope, scanfindings.SetAside{}, "earlier")
		testutil.FailErr(t, tc.name+" accounting at an earlier revision", err)
		if preview.RevisionMoved || !moved.RevisionMoved || moved.Revision != inventory.Revision || len(moved.Groups) != tc.rows {
			t.Errorf("%s: at its own revision moved %v, at an earlier one %+v", tc.name, preview.RevisionMoved, moved)
		}
	}
}
