package decide

import (
	"context"
	"slices"
	"testing"
	"time"
)

type ledgerTestDecider struct {
	engine Engine
	score  float64
}

func (d ledgerTestDecider) Decide(context.Context, Head, any, map[string]Question) (Result, error) {
	return Result{}, ErrUnavailable
}

func (d ledgerTestDecider) Rank(_ context.Context, _ Head, _ string, candidates []string) ([]float64, Engine, error) {
	scores := make([]float64, len(candidates))
	for i := range scores {
		scores[i] = d.score
	}
	return scores, d.engine, nil
}

func (d ledgerTestDecider) HoldPriority(context.Context) func() { return func() {} }
func (d ledgerTestDecider) Available() bool                     { return true }
func (d ledgerTestDecider) Loaded(Head) bool                    { return true }
func (d ledgerTestDecider) Speed() time.Duration                { return 0 }

func TestRerankLedgerSumsAnsweredCallsOnly(t *testing.T) {
	ledger := NewRerankLedger()
	if ledger.Receipt() != nil {
		t.Fatal("an empty ledger must carry no receipt")
	}
	engine := Engine{Name: "Bialy", Model: "mmbert-base", Head: "code-rank"}
	// Feed sites out of alphabetical order with a duplicate answered site and an abstention.
	ledger.Record(Outcome{Site: SiteSummarizeStructure, Engine: engine, Candidates: 30, Scored: 24, Elapsed: 60 * time.Millisecond})
	ledger.Record(Outcome{Site: SiteWebPages, Candidates: 12, Abstained: true, Reason: AbstainNothingToRank, Elapsed: 5 * time.Millisecond})
	ledger.Record(Outcome{Site: SiteSummarizeDefinitions, Engine: engine, Candidates: 40, Scored: 24, Elapsed: 90 * time.Millisecond})
	ledger.Record(Outcome{Site: SiteSummarizeStructure, Engine: engine, Candidates: 10, Scored: 8, Elapsed: 25 * time.Millisecond})
	got := ledger.Receipt()
	if got == nil {
		t.Fatal("answered calls must produce a receipt")
	}
	if got.Engine != "Bialy" || got.Candidates != 80 || got.Scored != 56 || got.ElapsedMs != 175 {
		t.Fatalf("receipt = %+v", got)
	}
	wantSites := []string{"summarize_definitions", "summarize_structure"}
	if !slices.Equal(got.Sites, wantSites) {
		t.Fatalf("sites = %v, want %v (each answered site once, sorted)", got.Sites, wantSites)
	}

	abstaining := NewRerankLedger()
	abstaining.Record(Outcome{Site: SiteWebPages, Abstained: true, Reason: AbstainEngineUnavailable})
	if abstaining.Receipt() != nil {
		t.Fatal("a ledger of abstentions must carry no receipt")
	}
	if (*RerankLedger)(nil).Receipt() != nil {
		t.Fatal("a nil ledger must carry no receipt")
	}
}

func TestRerankerRecordsOutcomesOnItsLedger(t *testing.T) {
	ledger := NewRerankLedger()
	rr := Reranker{}.WithLedger(ledger)
	if _, out := rr.Rerank(t.Context(), SiteWebPages, "task", []float64{1, 2}, []string{"a", "b"}); !out.Abstained {
		t.Fatal("a reranker without an engine abstains")
	}
	if len(ledger.outcomes) != 1 || !ledger.outcomes[0].Abstained || ledger.outcomes[0].Site != SiteWebPages {
		t.Fatalf("ledger outcomes = %+v, want the abstention recorded", ledger.outcomes)
	}
	if ledger.Receipt() != nil {
		t.Fatalf("abstention-only ledger must have no receipt, got %+v", ledger.Receipt())
	}

	engine := Engine{Name: "Bialy", Model: "mmbert-base", Head: "code-rank=v1"}
	enabledLedger := NewRerankLedger()
	enabled := Reranker{
		Decider: ledgerTestDecider{engine: engine, score: 3.0},
		Policies: Policies{
			SiteSummarizeStructure:   {Enabled: true, Deadline: time.Second, MaxCandidates: 2, Chunk: 2, Weight: 0.5},
			SiteSummarizeDefinitions: {Enabled: true, Deadline: time.Second, MaxCandidates: 3, Chunk: 2, Weight: 0.5},
		},
	}.WithLedger(enabledLedger)

	if _, out := enabled.Rerank(t.Context(), SiteSummarizeStructure, "rank structure", []float64{0.9, 0.5, 0.1}, []string{"s1", "s2", "s3"}); out.Abstained {
		t.Fatalf("first enabled call abstained: %+v", out)
	}
	if _, out := enabled.Rerank(t.Context(), SiteSummarizeDefinitions, "rank defs", []float64{0.8, 0.2}, []string{"d1", "d2"}); out.Abstained {
		t.Fatalf("second enabled call abstained: %+v", out)
	}
	if _, out := enabled.Rerank(t.Context(), SiteSummarizeStructure, "rank structure again", []float64{0.7, 0.3}, []string{"s4", "s5"}); out.Abstained {
		t.Fatalf("duplicate-site enabled call abstained: %+v", out)
	}
	if _, out := enabled.Rerank(t.Context(), SiteWebPages, "disabled site", []float64{0.6, 0.4}, []string{"w1", "w2"}); !out.Abstained {
		t.Fatalf("disabled site must abstain: %+v", out)
	}

	if len(enabledLedger.outcomes) != 4 {
		t.Fatalf("recorded %d outcomes, want 4", len(enabledLedger.outcomes))
	}
	receipt := enabledLedger.Receipt()
	if receipt == nil {
		t.Fatal("enabled reranker calls must produce a ledger receipt")
	}
	if receipt.Engine != "Bialy" || receipt.Candidates != 7 || receipt.Scored != 6 {
		t.Fatalf("receipt = %+v, want Engine=Bialy Candidates=7 Scored=6", receipt)
	}
	wantSites := []string{"summarize_definitions", "summarize_structure"}
	if !slices.Equal(receipt.Sites, wantSites) {
		t.Fatalf("receipt sites = %v, want %v", receipt.Sites, wantSites)
	}
}
