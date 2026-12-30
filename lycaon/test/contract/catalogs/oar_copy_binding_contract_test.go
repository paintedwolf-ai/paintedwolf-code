package contract

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolreach"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

// A diagnostic can identify missing evidence but only the frozen request can
// make a read of the session records available to its reader. Where a tool
// answers the same question, it takes the place of the query for a reader
// without the records.
func TestStockRecordRepairsFollowFrozenRequest(t *testing.T) {
	t.Parallel()
	root := contractcheck.RepoRoot(t)
	contractcheck.FailErr(t, "install catalog", anchorcatalog.InstallFile(filepath.Join(root,
		"lycaon", "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml")))
	loader, err := oar.NewLoader(filepath.Join(root, "schemas"))
	contractcheck.FailErr(t, "oar loader", err)
	rules, err := loader.LoadEffectivePolicyWithCatalog(extpackstest.StockCatalog(t))
	contractcheck.FailErr(t, "load stock policy", err)
	withheld := recordrelations.Reach{Kinds: map[recordrelations.Kind]bool{}}
	// The tool that answers what a relation answers; no tool lists the others.
	stands := map[string]string{
		string(recordrelations.ObservationLines): "recall",
		string(recordrelations.Workers):          "pack_board",
		string(recordrelations.WorkerRounds):     "pack_board",
	}
	tools := []string{"recall", "pack_board"}
	everything := append([]string{toolreach.ProgramTool}, tools...)
	readers := []struct {
		name         string
		reach        toolreach.Request
		reads, stand bool
	}{
		{"records and tools", promptstest.RecordsReach(t, recordrelations.Reach{}, everything...), true, false},
		{"records without the tools", promptstest.RecordsReach(t, recordrelations.Reach{}, toolreach.ProgramTool), true, false},
		{"records withheld, tools", promptstest.RecordsReach(t, withheld, everything...), false, true},
		{"no command, tools", promptstest.StockToolReach(t, append([]string{"read"}, tools...)...), false, true},
		{"neither", promptstest.RecordsReach(t, withheld, toolreach.ProgramTool), false, false},
	}
	checked := map[string]int{}
	for _, rule := range rules.All() {
		if rule.NextSteps == nil {
			continue
		}
		at := slices.IndexFunc(rule.NextSteps.Steps, func(s oar.NextStep) bool { return s.Record != "" })
		if at < 0 {
			continue
		}
		tool := stands[rule.NextSteps.Steps[at].Record]
		checked[tool]++
		t.Run(rule.ID, func(t *testing.T) {
			t.Parallel()
			for _, reader := range readers {
				gc := oar.NewGuardContext()
				gc.Anchor = rule.Anchor
				gc.Reach = reader.reach
				gc.ObserveToolCall("read", nil)
				gc.Refusals.RefusedConnectPorts = []string{"5432"}
				gc.ObservationData = map[string]any{"path": "src/file.go", "citation_file": `"$app/src/file.go"`, "missing_summary_count": int64(0)}
				gc.PutRejectData(rule.ID, gc.ObservationData)
				result := oar.ResolveNextSteps(toolreach.WithRequest(t.Context(), reader.reach), rule, gc)
				contractcheck.FailErr(t, "resolve stock repair", result.Err)
				got := slices.ContainsFunc(result.Calls, func(call toolreach.Call) bool { return call.Program == "sqlite3" })
				if got != reader.reads {
					t.Fatalf("%s: a record query offered = %t, want %t", reader.name, got, reader.reads)
				}
				for _, other := range tools {
					offered := slices.ContainsFunc(result.Calls, func(call toolreach.Call) bool { return call.Tool == other })
					if want := other == tool && reader.stand; offered != want {
						t.Fatalf("%s: %s offered = %t, want %t", reader.name, other, offered, want)
					}
				}
			}
		})
	}
	for _, tool := range tools {
		if checked[tool] == 0 {
			t.Fatalf("no stock rule reads a relation %s answers for", tool)
		}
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
