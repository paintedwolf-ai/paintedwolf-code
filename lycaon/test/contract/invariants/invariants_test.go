package invariants_test

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"
	"github.com/lycaon/lycaon/test/contract/invariants/outbox"
	"github.com/lycaon/lycaon/test/contract/invariants/vendorpin"
	"github.com/paintedwolf-ai/snib/snibtest"
)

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
	code := snibtest.Run(m, vendorpin.Family, outbox.Family)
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
		"closure":         true,
		"enum-closure":    true,
		"forbidden-calls": true,
		"outbox-closure":  true,
		"spec-sync":       true,
		"sql-schema":      true,
	}
	for _, family := range families {
		if typedFamilies[family.Name] {
			runFamily(family)
		}
	}
	for _, family := range families {
		if !typedFamilies[family.Name] {
			runFamily(family)
		}
	}
}
