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
	for _, tc := range []struct {
		name  string
		input int
	}{
		{name: "above_floor", input: 800},
		{name: "below_floor", input: 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := DefaultCaps()
			caps.Pack.InputBudgetTokens = tc.input
			caps.Pack.WireBudgetTokens = 2400
			eng := NewEngine(fakeGather{GatherResult{Mode: ModeRepo}}, caps)
			eng.WireFit = func(Result) int { return 0 }
			eng.WireEnvelopeTokens = 100
			if got := eng.initialPackBudget(); got != tc.input {
				t.Fatalf("initialPackBudget = %d want configured input %d", got, tc.input)
			}
		})
	}
}

func TestRunUsesInitialPackBudgetWithWireEnvelope(t *testing.T) {
	caps := DefaultCaps()
	caps.Pack.WireBudgetTokens = 2000
	structure := wireFitStructure(30)

	runWithEnvelope := func(envelope int) (Result, Result) {
		eng := NewEngine(fakeGather{GatherResult{Mode: ModeRepo, Structure: structure}}, caps)
		baseEst := wireFitEstimator(caps, 600)
		var first Result
		var calls int
		eng.WireFit = func(r Result) int {
			if calls == 0 {
				first = r
			}
			calls++
			return baseEst(r)
		}
		eng.WireEnvelopeTokens = envelope
		res, err := eng.Run(context.Background(), Request{Task: "explain handlers", Path: "pkg"})
		if err != nil {
			t.Fatalf("run (envelope=%d): %v", envelope, err)
		}
		if calls == 0 {
			t.Fatalf("WireFit was not called (envelope=%d)", envelope)
		}
		return first, res
	}

	firstWithoutReserve, _ := runWithEnvelope(0)
	firstWithReserve, resWithReserve := runWithEnvelope(600)

	wantInitialCap := caps.Pack.WireBudgetTokens - 600
	if firstWithReserve.Orchestration.Curator.BudgetTokensSpent > wantInitialCap {
		t.Fatalf("initial budget_tokens_spent with reserve = %d exceeds wire-envelope cap %d",
			firstWithReserve.Orchestration.Curator.BudgetTokensSpent, wantInitialCap)
	}
	if firstWithReserve.Orchestration.Curator.BudgetTokensSpent >= firstWithoutReserve.Orchestration.Curator.BudgetTokensSpent {
		t.Fatalf("initial budget_tokens_spent did not shrink with reserve: with=%d without=%d",
			firstWithReserve.Orchestration.Curator.BudgetTokensSpent, firstWithoutReserve.Orchestration.Curator.BudgetTokensSpent)
	}
	estWith := caps.EstimatePackTokens(firstWithReserve.Pack)
	estWithout := caps.EstimatePackTokens(firstWithoutReserve.Pack)
	if estWith >= estWithout {
		t.Fatalf("first WireFit pack tokens did not shrink with reserve: with=%d without=%d", estWith, estWithout)
	}
	if resWithReserve.Orchestration.Curator.BudgetTokensSpent > caps.Pack.InputBudgetTokens {
		t.Fatalf("budget_tokens_spent = %d exceeds input cap %d",
			resWithReserve.Orchestration.Curator.BudgetTokensSpent, caps.Pack.InputBudgetTokens)
	}
}

func TestFitWireUpdatesChildrenReturnedAndDeduplicatesNextActions(t *testing.T) {
	caps := DefaultCaps()
	caps.Pack.WireBudgetTokens = 120
	caps.Pack.NextActionsMax = 6

	subtree := &SubtreeNode{
		Path: "pkg", Kind: SubtreeKindDir,
		Material: Material{SourceFiles: 5, Defs: 5},
		Children: []*SubtreeNode{
			{Path: "pkg/a.go", Kind: SubtreeKindFile, Material: Material{SourceFiles: 1, Defs: 1}},
			{Path: "pkg/b.go", Kind: SubtreeKindFile, Material: Material{SourceFiles: 1, Defs: 1}},
			{Path: "pkg/c.go", Kind: SubtreeKindFile, Material: Material{SourceFiles: 1, Defs: 1}},
			{Path: "pkg/d.go", Kind: SubtreeKindFile, Material: Material{SourceFiles: 1, Defs: 1}},
			{Path: "pkg/e.go", Kind: SubtreeKindFile, Material: Material{SourceFiles: 1, Defs: 1}},
		},
	}
	structure := make([]StructureCandidate, 0, len(subtree.Children))
	for _, ch := range subtree.Children {
		structure = append(structure, StructureCandidate{
			RelPath: ch.Path, Kind: StructureKindFile,
			Symbols: []StructureSymbol{{Name: "Handler", Kind: "func", Line: 1}},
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
