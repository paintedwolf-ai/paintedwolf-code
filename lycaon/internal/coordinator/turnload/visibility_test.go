package turnload

import (
	"context"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"reflect"
	"testing"
)

func TestFallbackVisibilityPreservesRequestProvenance(t *testing.T) {
	ledger := NewLedger()
	opening := TurnOpening{OpeningMessageID: "turn", Loadable: []string{"task", "search"}}
	ledger.BeginTurn("s", opening, Decision{Failure: RankingUnavailable, Abstained: true})
	if got := ledger.Active("s"); !reflect.DeepEqual(got, map[string]bool{"task": true, "search": true}) {
		t.Fatalf("active tools = %v", got)
	}
	if !ledger.FullCatalog("s") || len(ledger.Needed("s")) != 0 {
		t.Fatal("fallback invented demand or hid the catalog")
	}
	for _, load := range ledger.Standing("s").Tools {
		if load.Source != SourceFallback || load.P != 0 || load.Need != "" {
			t.Fatalf("fallback provenance = %+v", load)
		}
	}
	ledger.Activate("s", []string{"task"}, "delegate")
	restored := NewLedger()
	restored.Restore("s", ledger.Standing("s"), nil)
	if !restored.FullCatalog("s") || !reflect.DeepEqual(restored.Needed("s"), []string{"task"}) {
		t.Fatal("restart lost visibility or request provenance")
	}
	// A warm boundary preserves visibility but applies the current permitted set.
	opening.Loadable = []string{"task", "read"}
	opening.Boundary = Boundary{Cache: CacheWarm}
	restored.BeginTurn("s", opening, Decision{})
	if !restored.FullCatalog("s") || !reflect.DeepEqual(restored.Active("s"), map[string]bool{"task": true, "read": true}) {
		t.Fatalf("warm surface = %+v", restored.Standing("s"))
	}
	opening.Boundary = Boundary{Cache: CacheCold}
	restored.BeginTurn("s", opening, Decision{Abstained: true})
	if !restored.FullCatalog("s") {
		t.Fatal("an undecided cold turn hid the catalog")
	}
	restored.BeginTurn("s", opening, Decision{})
	if restored.FullCatalog("s") || !reflect.DeepEqual(restored.Active("s"), map[string]bool{"task": true}) {
		t.Fatalf("healthy cold surface = %+v", restored.Standing("s"))
	}
}

func TestMidTurnSelectionFailureExpandsOnlyPermittedTools(t *testing.T) {
	for _, failure := range []RankingFailure{RankingUnavailable, RankingDisabled, RankingTimeout, RankingFault, RankingCanceled, ""} {
		t.Run(string(failure), func(t *testing.T) {
			ledger := NewLedger()
			ledger.BeginTurn("s", TurnOpening{Loadable: []string{"task", "read"}}, Decision{Tools: map[string]float64{"read": .9}})
			ledger.ExposeCatalog("s", failure)
			if ledger.FullCatalog("s") != failure.RequiresFullCatalog() {
				t.Fatalf("catalog state for %q", failure)
			}
			if ledger.Active("s")["task"] != failure.RequiresFullCatalog() {
				t.Fatalf("tool state for %q", failure)
			}
		})
	}
}

func TestContinuationReconcilesRestoredVisibility(t *testing.T) {
	ledger := NewLedger()
	ledger.Restore("s", Standing{Tools: []Load{{Tool: "removed", Source: SourcePredicted}}}, nil)
	ledger.ReconcileCatalog("s", "opening", Surface{Loadable: []string{"task"}}, RankingUnavailable)
	if !ledger.FullCatalog("s") || !reflect.DeepEqual(ledger.Active("s"), map[string]bool{"task": true}) {
		t.Fatalf("continuation = %+v", ledger.Standing("s"))
	}
	ledger.BeginUndecidedTurn("s", TurnOpening{Loadable: []string{"task", "search"}, Boundary: Boundary{Cache: CacheCold}})
	if !ledger.FullCatalog("s") || len(ledger.Active("s")) != 2 {
		t.Fatalf("undecided = %+v", ledger.Standing("s"))
	}
}

func TestSelectionFailureIsTypedWithoutMatchingReason(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want RankingFailure
	}{{decide.ErrDisabled, RankingDisabled}, {decide.ErrUnavailable, RankingUnavailable}, {decide.ErrDeadline, RankingTimeout}, {context.Canceled, RankingCanceled}} {
		got := Decide(t.Context(), &decidetest.Fake{Err: tc.err}, testSpec(), State{}, fixtureCandidates())
		if got.Failure != tc.want {
			t.Fatalf("failure = %q, want %q", got.Failure, tc.want)
		}
	}
	if got := Decide(t.Context(), &decidetest.Fake{}, testSpec(), State{}, nil); got.Failure != "" {
		t.Fatalf("empty candidate set became a failure: %+v", got)
	}
}

func TestLedgerRequiredActivePreservesFamiliesAndDurableState(t *testing.T) {
	for _, tc := range []struct {
		src  Source
		want bool
	}{
		{SourcePredicted, true},
		{SourceFallback, true},
		{SourceRequested, false},
		{SourceCompanion, false},
		{Source("future_non_speculative"), false},
	} {
		if got := tc.src.OptionalForBudget(); got != tc.want {
			t.Fatalf("Source(%q).OptionalForBudget() = %v, want %v", tc.src, got, tc.want)
		}
	}
	var nilLedger *Ledger
	if nilLedger.RequiredActive("s") != nil {
		t.Fatal("nil ledger reported required active loads")
	}
	ledger := NewLedger()
	if ledger.RequiredActive("s") != nil {
		t.Fatal("empty ledger reported required active loads")
	}
	loadable := []string{"web_search", "fetch_url", "read_findings", "scan_pack"}
	ledger.BeginTurn("s", TurnOpening{
		OpeningMessageID: "u1",
		Loadable:         loadable,
		Boundary:         Boundary{Cache: CacheCold, Reason: ColdFirstTurn},
	}, Decision{Tools: map[string]float64{"read_findings": 0.9}, Failure: RankingUnavailable})
	ledger.Activate("s", []string{"web_search"}, "look up docs")

	beforeStanding := ledger.Standing("s")
	beforeActive := ledger.Active("s")
	required := ledger.RequiredActive("s")
	// A family companion remains required even when first loaded by fallback.
	if !required["web_search"] || !required["fetch_url"] {
		t.Fatalf("required active missing explicit tool or family companion: %+v", required)
	}
	if required["read_findings"] || required["scan_pack"] {
		t.Fatalf("required active retained optional tools: %+v", required)
	}
	if !ledger.FullCatalog("s") || !reflect.DeepEqual(ledger.Active("s"), beforeActive) || !reflect.DeepEqual(ledger.Standing("s"), beforeStanding) {
		t.Fatalf("RequiredActive mutated durable ledger state: got %+v, want %+v", ledger.Standing("s"), beforeStanding)
	}
	restored := NewLedger()
	restored.Restore("s", beforeStanding, nil)
	if got := restored.Standing("s"); !restored.FullCatalog("s") || !reflect.DeepEqual(got, beforeStanding) {
		t.Fatalf("restored standing = %+v, want %+v", got, beforeStanding)
	}
	if active, retained := restored.Active("s"), restored.RequiredActive("s"); len(active) != 0 || len(retained) != 0 {
		t.Fatalf("restore granted authority before catalog reconciliation: active=%v required=%v", active, retained)
	}
	restored.BeginTurn("s", TurnOpening{
		OpeningMessageID: "u2",
		Loadable:         loadable,
		Boundary:         Boundary{Cache: CacheWarm},
	}, Decision{})
	if !restored.FullCatalog("s") || !reflect.DeepEqual(restored.Active("s"), beforeActive) {
		t.Fatalf("next turn lost standing state: %+v", restored.Standing("s"))
	}
	if got := restored.RequiredActive("s"); !reflect.DeepEqual(got, required) {
		t.Fatalf("reconciled required family = %v, want %v", got, required)
	}
}
