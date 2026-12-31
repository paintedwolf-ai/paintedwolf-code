package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/scan/scantest"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowreview "github.com/lycaon/lycaon/internal/workflow/review"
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

type testNoFullScans struct{}

func (testNoFullScans) RequestFull(context.Context, string, []string, api.ScanTrigger, scanbase.FullScanContext) (scanbase.FullPass, error) {
	return scanbase.FullPass{}, errors.New("not used")
}

// With 65 unaccounted groups, the refusal reports omitted rows and omitted ids
// via real host next-steps, and following the advised scan_query accounting and
// groups calls finds the 65th group id and its full row.
func TestSubmitVerdictInventoryUnaccountedLookupFinds65thGroup(t *testing.T) {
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
	schemas, err := toolschema.LoadSchemaDir(filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load shipped tool schemas", err)
	verdictReg, err := tools.NewCatalogRegistry(schemas)
	testutil.FailErr(t, "build catalog registry", err)
	testutil.FailErr(t, "register verdict", workflowreview.RegisterSubmitVerdictTool(verdictReg, mgr.Verdicts))
	_, submitErr := verdictReg.Run(t.Context(), "submit_verdict", map[string]any{
		"verdict": map[string]any{"verdict": "SELECTED", "claims": []any{}, "set_asides": []any{}},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "coordinator", SessionID: run.SessionID},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "r1", Label: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "r1"},
	})
	reject := toolrejection.AsToolReject(submitErr)
	if reject == nil || reject.Code != policycode.SubmitVerdictInventoryUnaccounted {
		t.Fatalf("submit_verdict err = %v, want SubmitVerdictInventoryUnaccounted", submitErr)
	}
	details := reject.Data
	listedIDs, _ := details["unaccounted_group_ids"].([]string)
	if len(listedIDs) != 64 || details["unaccounted_omitted"] != 1 || details["unaccounted_groups_omitted"] != 41 {
		t.Fatalf("unexpected bounds: ids=%d omitted=%v rows_omitted=%v", len(listedIDs), details["unaccounted_omitted"], details["unaccounted_groups_omitted"])
	}
	omittedGroup := groups[64]

	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load stock hints", err)
	loader, err := oar.NewLoader(filepath.Join("..", "..", "..", "schemas"))
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "LoadEffectivePolicy", err)

	data := maps.Clone(details)
	data["rejection_code"] = reject.Code.String()
	data["rejection_reason"] = details["reason"]
	ctx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"scan_query"}))
	rendered := guidance.EnvelopeHintMessage(ctx, hints, tools.HintNextStepsResolver(rs), policycode.SubmitVerdictInventoryUnaccounted.String(), data)
	if strings.Contains(rendered, "Account for exactly the listed ids") {
		t.Fatalf("refusal must not say 'Account for exactly the listed ids' when ids are omitted:\n%s", rendered)
	}
	for _, want := range []string{"41 rows omitted", `view="accounting"`, `view="groups"`, "scan_ids"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("refusal missing %q:\n%s", want, rendered)
		}
	}

	reg := tools.NewDefaultRegistry()
	scanners := &scantest.MockRegistry{Scanner: &scantest.MockScanner{}}
	testutil.FailErr(t, "register scan tools", scantoolapi.RegisterScanTools(reg, ledger, scantoolapi.ResultViews{}, scanners, testNoFullScans{}, nil, nil, mgr.Inventory))
	tctx := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: run.SessionID, ProjectID: run.ProjectID},
		Source:   tools.InvocationSource{Roots: []projectroot.RootRef{{ID: "root", Path: dir, IsPrimary: true}}, ActiveRootID: "root"},
	}

	// 1. Advised accounting call finds the 65th omitted group id as unaccounted with candidate=false.
	accRaw, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids": []any{"scan-65"},
		"view":     "accounting",
		"limit":    100,
	}, tctx)
	testutil.FailErr(t, "scan_query accounting", err)
	var accResp struct {
		Groups []struct {
			ID        string `json:"id"`
			Status    string `json:"status"`
			Candidate bool   `json:"candidate"`
		} `json:"groups"`
	}
	testutil.FailErr(t, "decode accounting", json.Unmarshal([]byte(accRaw), &accResp))
	foundAccounting := false
	for _, g := range accResp.Groups {
		if g.ID == omittedGroup.ID && g.Status == "unaccounted" && !g.Candidate {
			foundAccounting = true
			break
		}
	}
	if !foundAccounting {
		t.Fatalf("accounting view did not return 65th group %q as unaccounted with candidate=false", omittedGroup.ID)
	}

	// 2. Advised groups call returns the 65th group's full row (scanner, rule, locations).
	grpRaw, err := reg.Run(t.Context(), "scan_query", map[string]any{
		"scan_ids": []any{"scan-65"},
		"view":     "groups",
		"limit":    100,
	}, tctx)
	testutil.FailErr(t, "scan_query groups", err)
	var grpResp struct {
		Groups []scanfindings.FindingGroup `json:"groups"`
	}
	testutil.FailErr(t, "decode groups", json.Unmarshal([]byte(grpRaw), &grpResp))
	foundRow := false
	for _, g := range grpResp.Groups {
		if g.ID == omittedGroup.ID && g.Scanner == omittedGroup.Scanner && g.RuleID == omittedGroup.RuleID && len(g.Locations) > 0 {
			foundRow = true
			break
		}
	}
	if !foundRow {
		t.Fatalf("groups view did not return full row for 65th group %q", omittedGroup.ID)
	}
}
