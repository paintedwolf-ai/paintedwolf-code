package invariants_test

import (
	"context"
	"os"
	"testing"

	"github.com/paintedwolf-ai/snib/snibtest"

	"github.com/lycaon/lycaon/internal/extpacks"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
	"github.com/lycaon/lycaon/test/contract/invariants/refusalwrites"
	"github.com/lycaon/lycaon/test/contract/invariants/specsync"
)

var suiteEvidence *invariants.EvidenceRecorder

func TestMain(m *testing.M) {
	gittestsetup.Enable()
	// Production readers consult the process's active catalog. The invariants judge
	// the stock catalog, so it is active before any rule runs.
	stock, err := promptrender.LoadStock(context.Background())
	if err != nil {
		println("invariants: load the stock catalog:", err.Error())
		os.Exit(1)
	}
	extpacks.SetActive(stock.Catalog)
	suiteEvidence = invariants.NewEvidenceRecorder("invariants", "github.com/lycaon/lycaon/test/contract/invariants", families...)
	code := snibtest.Run(m, families...)
	if corpus, err := invariants.Shared(); err == nil {
		if stats := corpus.Stats(); stats.GoParses > 0 {
			println("invariants: a test other than TestInvariants loaded the Go tree; give it a fixture, or make it a rule")
			code = 1
		}
		if err := corpus.Close(); err != nil {
			println("invariants:", err.Error())
			code = 1
		}
	}
	if err := suiteEvidence.WriteIfEnabled(code, true); err != nil {
		println("invariants: write evidence:", err.Error())
		code = 1
	}
	os.Exit(code)
}

// TestInvariants evaluates every rule of every family against the repository,
// one after another to avoid a 450-way goroutine fanout under -race. Non-Go
// families run first in their own corpus so their cached trees are released
// before the typed Go program loads; SSA families share one SSA program built
// once and released immediately afterward; family-local indexes end with each
// family.
func TestInvariants(t *testing.T) {
	runFamily := func(corpus *invariants.Corpus, family invariants.Family) {
		invariants.WithFamilyScope(func() {
			t.Run(family.Name, func(t *testing.T) {
				if len(family.Invariants) == 0 {
					t.Fatal("family has no rules")
				}
				seen := map[string]bool{}
				for _, rule := range family.Invariants {
					if seen[rule.Name] {
						t.Errorf("rule %s is declared twice", rule.Name)
						continue
					}
					seen[rule.Name] = true
					t.Run(rule.Name, func(t *testing.T) {
						res := invariants.Evaluate(corpus, snibtest.Rule(t, family, rule.Name))
						suiteEvidence.RecordResult(family.Name, rule.Name, res)
						if res.Failed() {
							t.Error(res.String())
						}
					})
				}
			})
		})
	}

	nonGoCorpus, err := invariants.Open()
	contractcheck.FailErr(t, "open the repository for non-Go families", err)
	for _, family := range nonGoFamilies {
		runFamily(nonGoCorpus, family)
	}
	if stats := nonGoCorpus.Stats(); stats.GoParses > 0 || stats.TypeChecks > 0 {
		t.Errorf("a non-Go family loaded the Go tree: %d parses, %d type-checks", stats.GoParses, stats.TypeChecks)
	}
	contractcheck.FailErr(t, "close the non-Go corpus", nonGoCorpus.Close())
	nonGoCorpus = nil

	corpus, err := invariants.Open()
	contractcheck.FailErr(t, "open the repository", err)
	t.Cleanup(func() { contractcheck.FailErr(t, "close the repository", corpus.Close()) })

	invariants.WithSharedSSA(func(typed *invariants.Program) func(*invariants.TypedPackage) bool {
		rw := refusalwrites.NeedsSSA(typed)
		ss := specsync.NeedsSSA(typed)
		return func(pkg *invariants.TypedPackage) bool {
			return rw(pkg) || ss(pkg)
		}
	}, func() {
		for _, family := range ssaFamilies {
			runFamily(corpus, family)
		}
	})
	for _, family := range goFamilies {
		runFamily(corpus, family)
	}
	if stats := corpus.Stats(); stats.GoParses > 1 || stats.TypeChecks > 1 {
		t.Errorf("the Go tree loaded more than once: %d parses, %d type-checks", stats.GoParses, stats.TypeChecks)
	}
}
