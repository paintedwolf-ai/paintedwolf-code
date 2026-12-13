package sourceapi

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestSourceAPIColdToWarmDeclarationTransitionWithoutPrewarming exercises a real
// SymbolExecutor cold-to-warm transition with ZERO test-only prewarming:
//  1. Cold request falls back seamlessly to live discovery & outlining, returns
//     ranked hits, and triggers coalesced background declaration warming.
//  2. Subsequent request consumes the warm declaration inventory directly with
//     zero files outlined and identical ranked hits.
func TestSourceAPIColdToWarmDeclarationTransitionWithoutPrewarming(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	root := t.TempDir()
	testutil.FailErr(t, "write alpha.go", os.WriteFile(filepath.Join(root, "alpha.go"),
		[]byte("package p\n\ntype ColdToWarmTarget struct{}\n\nfunc ColdToWarmHelper() {}\n"), 0o600))
	testutil.FailErr(t, "write beta.go", os.WriteFile(filepath.Join(root, "beta.go"),
		[]byte("package p\n\nfunc ColdToWarmTarget() {}\n"), 0o600))

	repochangetest.Watch(t, root)
	testutil.WaitFor(t, "watcher coverage complete", func() bool {
		cov := repochange.Coverage(root)
		return cov.Watching && cov.Complete && !cov.Faulted
	})

	reg := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), reg, root)
	testutil.FailErr(t, "create project", err)
	testutil.FailErr(t, "await index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}))

	exec := NewSymbolExecutor(reg)
	leg := search.PlanLeg{
		Symbol: &search.SymbolPlanLeg{
			Name:   "ColdToWarmTarget",
			Query:  search.TextExpr{Text: "ColdToWarmTarget"},
			Cap:    20,
			Budget: search.BudgetComplete,
			Roots: []search.CodeRoot{{
				ProjectID: p.ID,
				RootID:    p.Roots[0].ID,
				Path:      p.Roots[0].Path,
			}},
		},
	}

	// 1. Cold call: must succeed via live discovery fallback AND trigger background warming.
	coldReport, err := exec.Run(t.Context(), leg)
	testutil.FailErr(t, "cold symbol executor run", err)
	if len(coldReport.Hits) != 2 || coldReport.Symbol.FilesOutlined == 0 {
		t.Fatalf("cold report = hits=%d filesOutlined=%d, want 2 hits via live fallback",
			len(coldReport.Hits), coldReport.Symbol.FilesOutlined)
	}

	// 2. Subsequent call transitions to warm indexed declarations (FilesOutlined == 0)
	// with identical ranked hits and zero test-only prewarming!
	var warmReport search.ExecutorReport
	testutil.WaitFor(t, "sourceapi transitions cold to warm", func() bool {
		rep, rErr := exec.Run(t.Context(), leg)
		if rErr != nil {
			return false
		}
		if len(rep.Hits) == 2 && rep.Symbol.FilesOutlined == 0 {
			warmReport = rep
			return true
		}
		time.Sleep(25 * time.Millisecond)
		return false
	})

	for i := range coldReport.Hits {
		if warmReport.Hits[i].ID != coldReport.Hits[i].ID {
			t.Fatalf("hit[%d] mismatch: warm=%s cold=%s", i, warmReport.Hits[i].ID, coldReport.Hits[i].ID)
		}
	}
}
