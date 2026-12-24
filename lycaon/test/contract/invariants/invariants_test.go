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
	os.Exit(code)
}

// TestInvariants evaluates every rule of every family against the repository,
// one after another to avoid a 450-way goroutine fanout under -race. The typed
// program is most of this binary's memory and only this test reads it, so it
// ends with the test instead of staying while the examples run.
func TestInvariants(t *testing.T) {
	corpus, err := invariants.Open()
	contractcheck.FailErr(t, "open the repository", err)
	t.Cleanup(func() { contractcheck.FailErr(t, "close the repository", corpus.Close()) })
	snibtest.Check(t, corpus, families...)
	if stats := corpus.Stats(); stats.GoParses > 1 || stats.TypeChecks > 1 {
		t.Errorf("the Go tree loaded more than once: %d parses, %d type-checks", stats.GoParses, stats.TypeChecks)
	}
}
