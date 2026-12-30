package promptrender_test

import (
	"context"
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	guidancetestsetup "github.com/lycaon/lycaon/internal/testsetup/guidance"
	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/promptrender"

	"github.com/paintedwolf-ai/snib/snibtest"
)

var promptRenderEvidence = invariants.NewEvidenceRecorder("promptrender", "github.com/lycaon/lycaon/test/contract/invariants/promptrender", promptrender.Family)

func TestMain(m *testing.M) {
	// Generated worktree cases run the pinned Git.
	gittestsetup.Enable()
	// Production readers consult the process's active catalog; the family
	// judges the stock catalog.
	stock, err := promptrender.LoadStock(context.Background())
	if err != nil {
		println("promptrender: load the stock catalog:", err.Error())
		os.Exit(1)
	}
	extpacks.SetActive(stock.Catalog)
	// Guidance cases render through the process renderer a session build
	// installs; no rule may depend on another installing it first.
	guidancetestsetup.Install()
	code := snibtest.Run(m, promptrender.Family)
	closeErr := false
	if corpus, err := invariants.Shared(); err == nil {
		if err := corpus.Close(); err != nil {
			println("promptrender:", err.Error())
			closeErr = true
			code = 1
		}
	}
	if err := promptRenderEvidence.WriteIfEnabled(code, closeErr); err != nil {
		println("promptrender: write invariant evidence:", err.Error())
		code = 1
	}
	os.Exit(code)
}
