package invariants_test

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
)

func TestMain(m *testing.M) {
	// Production readers consult the process's active catalog. The invariants judge
	// the stock catalog, so it is active before any rule runs.
	content, err := extpacks.DiscoverStockContent()
	if err != nil {
		println("invariants: load the stock catalog:", err.Error())
		os.Exit(1)
	}
	extpacks.SetActive(extpacks.Resolve(context.Background(), extpacks.ResolveInput{
		Packs:   content,
		Desired: extpacks.EmptyDesired(),
	}))
	code := m.Run()
	if corpus, err := invariants.Shared(); err == nil {
		if stats := corpus.Stats(); stats.GoParses > 1 || stats.TypeChecks > 1 {
			println("invariants: the Go corpus loaded more than once:", stats.GoParses, "parses,", stats.TypeChecks, "type-checks")
			code = 1
		}
		if err := corpus.Close(); err != nil {
			println("invariants:", err.Error())
			code = 1
		}
	}
	os.Exit(code)
}

// TestInvariants evaluates every rule of every family against the repository.
// Running families sequentially avoids a 450-way goroutine fanout under -race
// while keeping the shared typed program usable for the process lifetime.
func TestInvariants(t *testing.T) {
	corpus, err := invariants.Shared()
	contractcheck.FailErr(t, "invariants.Shared failed", err)
	runFamily := func(family invariants.Family) {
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
					if res := invariants.Evaluate(corpus, rule); res.Failed() {
						t.Error(res.String())
					}
				})
			}
		})
	}
	typedFamilies := map[string]bool{
		"classification":     true,
		"closure":            true,
		"enum-closure":       true,
		"error-text":         true,
		"fail-closed":        true,
		"forbidden-calls":    true,
		"message-classifier": true,
		"outbox-closure":     true,
		"provider-boundary":  true,
		"rendered-surface":   true,
		"spec-sync":          true,
		"sql-schema":         true,
		"untyped-boundary":   true,
		"vocab-sets":         true,
		"vocab-type":         true,
	}
	// Run non-typed families first, then spec-sync (which builds a temporary
	// SSA graph) before other typed families accumulate test AST and
	// tree-sitter caches.
	for _, family := range families {
		if !typedFamilies[family.Name] {
			runFamily(family)
		}
	}
	for _, family := range families {
		if family.Name == "spec-sync" {
			runFamily(family)
		}
	}
	for _, family := range families {
		if typedFamilies[family.Name] && family.Name != "spec-sync" {
			runFamily(family)
		}
	}
}
