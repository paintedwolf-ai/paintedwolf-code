package summarize

import (
	"context"
	"testing"
)

func TestInitialPackBudgetReservesEnvelope(t *testing.T) {
	caps := DefaultCaps()
	caps.Pack.WireBudgetTokens = 2400
	eng := NewEngine(fakeGather{GatherResult{Mode: ModeRepo}}, caps)
	eng.WireFit = func(Result) int { return 0 }
	eng.WireEnvelopeTokens = 400
	got := eng.initialPackBudget()
	want := caps.Pack.WireBudgetTokens - 400
	if got != want {
		t.Fatalf("initialPackBudget = %d want %d", got, want)
	}
}

func TestInitialPackBudgetDisabledWithoutWireFit(t *testing.T) {
	caps := DefaultCaps()
	eng := NewEngine(fakeGather{GatherResult{Mode: ModeRepo}}, caps)
	if got := eng.initialPackBudget(); got != 0 {
		t.Fatalf("initialPackBudget = %d want 0 without wire fit", got)
	}
}

func TestInitialPackBudgetClampsToConfiguredInput(t *testing.T) {
	caps := DefaultCaps()
	caps.Pack.InputBudgetTokens = 800
	caps.Pack.WireBudgetTokens = 2400
	eng := NewEngine(fakeGather{GatherResult{Mode: ModeRepo}}, caps)
	eng.WireFit = func(Result) int { return 0 }
	eng.WireEnvelopeTokens = 100
	if got := eng.initialPackBudget(); got != 800 {
		t.Fatalf("initialPackBudget = %d want configured input 800", got)
	}
}

func TestRunUsesInitialPackBudgetWithWireEnvelope(t *testing.T) {
	caps := DefaultCaps()
	structure := wireFitStructure(30)
	eng := NewEngine(fakeGather{GatherResult{Mode: ModeRepo, Structure: structure}}, caps)
	eng.WireFit = wireFitEstimator(caps, 600)
	eng.WireEnvelopeTokens = 600
	res, err := eng.Run(context.Background(), Request{Task: "explain handlers", Path: "pkg"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Orchestration.Curator.BudgetTokensSpent > caps.Pack.InputBudgetTokens {
		t.Fatalf("budget_tokens_spent = %d exceeds input cap %d",
			res.Orchestration.Curator.BudgetTokensSpent, caps.Pack.InputBudgetTokens)
	}
}

func TestFitWireUpdatesChildrenReturnedAndDeduplicatesNextActions(t *testing.T) {
	caps := DefaultCaps()
	caps.Pack.WireBudgetTokens = 120
	caps.Pack.NextActionsMax = 6

	subtree := &SubtreeNode{
		Path: "pkg", Kind: SubtreeKindDir,
		Material: MaterialCounts{SourceFiles: 5, Defs: 5},
		Children: []*SubtreeNode{
			{Path: "pkg/a.go", Kind: SubtreeKindFile, Material: MaterialCounts{SourceFiles: 1, Defs: 1}},
			{Path: "pkg/b.go", Kind: SubtreeKindFile, Material: MaterialCounts{SourceFiles: 1, Defs: 1}},
			{Path: "pkg/c.go", Kind: SubtreeKindFile, Material: MaterialCounts{SourceFiles: 1, Defs: 1}},
			{Path: "pkg/d.go", Kind: SubtreeKindFile, Material: MaterialCounts{SourceFiles: 1, Defs: 1}},
			{Path: "pkg/e.go", Kind: SubtreeKindFile, Material: MaterialCounts{SourceFiles: 1, Defs: 1}},
		},
	}
	structure := make([]StructureCandidate, 0, len(subtree.Children))
	for _, ch := range subtree.Children {
		structure = append(structure, StructureCandidate{
			RelPath: ch.Path, Kind: StructureKindFile,
			Symbols: []OutlineSymbol{{Name: "Handler", Kind: "func", Line: 1}},
		})
	}
	dup := NextAction{Tool: "read", Path: "pkg/a.go", Lines: "1-20", Why: "inspect"}
	eng := NewEngine(fakeGather{GatherResult{
		Mode:        ModeRepo,
		Subtree:     subtree,
		Structure:   structure,
		NextActions: []NextAction{dup, dup},
	}}, caps)
	eng.WireFit = func(res Result) int {
		return 80 + len(res.Pack.Identity)*30 + len(res.Pack.Skeleton)*30
	}

	res, err := eng.Run(context.Background(), Request{Task: "explain handlers", Path: "pkg"})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if res.Orchestration.Curator.WireFitPasses == 0 {
		t.Fatal("expected wire fit trimming to occur")
	}
	wantChildren := representedChildCount(subtree.Children, res.Pack)
	if res.Coverage.ChildrenReturned != wantChildren {
		t.Fatalf("ChildrenReturned = %d, want %d after wire trimming", res.Coverage.ChildrenReturned, wantChildren)
	}
	seen := map[string]bool{}
	for _, a := range res.NextActions {
		k := nextActionKey(normalizeNextAction(a))
		if seen[k] {
			t.Fatalf("duplicate next action returned: %+v (all: %+v)", a, res.NextActions)
		}
		seen[k] = true
	}
}
