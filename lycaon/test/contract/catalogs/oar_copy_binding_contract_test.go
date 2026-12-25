package contract

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolreach"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// recallTool is the native tool grounding repairs point at to recover a
// recorded observation.
const recallTool = "recall"

func stepsCall(steps []oar.NextStep, tool string) bool {
	for _, step := range steps {
		if step.Tool == tool || stepsCall(step.Or, tool) {
			return true
		}
	}
	return false
}

// A diagnostic can identify missing evidence but only the frozen request
// can make a recovery call available to the reader.
func TestStockRecallRepairsFollowFrozenRequest(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	contractcheck.FailErr(t, "install catalog", anchorcatalog.InstallFile(filepath.Join(root,
		"lycaon", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	contractcheck.FailErr(t, "oar loader", err)
	rules, err := loader.LoadEffectivePolicyWithCatalog(extpackstest.StockCatalog(t))
	contractcheck.FailErr(t, "load stock policy", err)
	var callers int
	for _, rule := range rules.All() {
		if rule.NextSteps == nil || !stepsCall(rule.NextSteps.Steps, recallTool) {
			continue
		}
		callers++
		t.Run(rule.ID, func(t *testing.T) {
			t.Parallel()
			for _, tc := range []struct {
				name       string
				offered    []string
				wantRecall bool
			}{
				{"callable", []string{recallTool, toolreach.ProgramTool}, true},
				{"unavailable", []string{toolreach.ProgramTool}, false},
				{"absent", nil, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					ctx := t.Context()
					if tc.offered != nil {
						request := toolreach.Offered(tc.offered).WithPrograms(func(string) bool { return true })
						ctx = toolreach.WithRequest(ctx, request)
					}
					for _, claimed := range []bool{true, false} {
						gc := oar.NewGuardContext()
						gc.Anchor = rule.Anchor
						gc.Reach = toolreach.FromContext(ctx)
						gc.ObserveToolCall("read", nil)
						gc.ObservationData = map[string]any{"can_recall": claimed, "path": "src/file.go", "citation_file": `"$app/src/file.go"`, "missing_summary_count": int64(0)}
						gc.PutRejectData(rule.ID, gc.ObservationData)
						result := oar.ResolveNextSteps(ctx, rule, gc)
						contractcheck.FailErr(t, "resolve stock repair", result.Err)
						found := false
						for _, call := range result.Calls {
							if call.Tool == recallTool {
								found = true
							}
							if !slices.Contains(tc.offered, call.Tool) {
								t.Fatalf("diagnostic can_recall=%t yielded unavailable tool %q", claimed, call.Tool)
							}
						}
						if found != tc.wantRecall {
							t.Fatalf("diagnostic can_recall=%t yielded recall=%t, want %t", claimed, found, tc.wantRecall)
						}
						for _, step := range rule.NextSteps.Steps {
							if step.Tool == recallTool && len(step.Or) > 0 && len(step.Or[0].Program) > 0 && len(tc.offered) > 0 {
								program := step.Or[0].Program[0]
								selected := slices.ContainsFunc(result.Calls, func(call toolreach.Call) bool { return call.Program == program })
								if selected == tc.wantRecall {
									t.Fatalf("alternative %q selected=%t with recall=%t", program, selected, tc.wantRecall)
								}
							}
						}
					}
				})
			}
		})
	}
	if callers == 0 {
		t.Fatalf("no stock rule calls %s in its next steps", recallTool)
	}
}

// Repairs can only point at recall where every turn offers it.
func TestRecallStickyOnEveryProfileAndSurface(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	if len(profiles) == 0 {
		t.Fatal("no tool profiles loaded")
	}
	for _, prof := range profiles {
		if !prof.ToolAllowed("recall") || !prof.ToolSticky("recall") {
			t.Errorf("profile %s does not keep recall sticky", prof.ID)
		}
	}
	catalog, err := surfacecatalog.Load()
	contractcheck.FailErr(t, "load surface catalog", err)
	for _, surfaceID := range catalog.SurfaceIDs() {
		plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surfaceID}, 1)
		contractcheck.FailErr(t, "CompileToolPlan "+surfaceID, err)
		if !slices.Contains(plan.ImmediateNames(), "recall") {
			t.Errorf("surface %s does not offer recall immediately", surfaceID)
		}
	}
}
