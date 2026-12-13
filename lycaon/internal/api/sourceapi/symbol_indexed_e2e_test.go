package sourceapi

import (
	"os"
	"path/filepath"
	"testing"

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
		return false
	})

	for i := range coldReport.Hits {
		if warmReport.Hits[i].ID != coldReport.Hits[i].ID {
			t.Fatalf("hit[%d] mismatch: warm=%s cold=%s", i, warmReport.Hits[i].ID, coldReport.Hits[i].ID)
		}
	}
}

func TestSourceAPISymbolSearchIndexedMatchesLiveAbbreviationsRankingAndCase(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	root := t.TempDir()
	testutil.FailErr(t, "write config.go", os.WriteFile(filepath.Join(root, "config.go"), []byte(
		"package p\n\nfunc ParseConfig() {}\nfunc ParseCfg() {}\nfunc MyParseCfgHelper() {}\nfunc CaféHandler() {}\n",
	), 0o600))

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
	cases := []struct {
		name          string
		query         string
		caseSensitive bool
		wantMinHits   int
	}{
		{name: "abbreviation_pc", query: "pc", wantMinHits: 2},
		{name: "mixed_contiguous_and_abbreviation", query: "ParseCfg", wantMinHits: 3},
		{name: "case_sensitive_ParseCfg", query: "ParseCfg", caseSensitive: true, wantMinHits: 2},
		{name: "unicode_case_fold", query: "café", wantMinHits: 1},
	}

	// Capture cold (live) baseline first, then wait for warm indexed declarations
	// and assert identical hit IDs, ranking order, and highlight spans.
	coldReports := make(map[string]search.ExecutorReport, len(cases))
	for _, tc := range cases {
		leg := search.PlanLeg{
			Symbol: &search.SymbolPlanLeg{
				Name:   tc.query,
				Query:  search.TextExpr{Text: tc.query},
				Flags:  search.MatchFlags{CaseSensitive: tc.caseSensitive},
				Cap:    20,
				Budget: search.BudgetComplete,
				Roots: []search.CodeRoot{{
					ProjectID: p.ID,
					RootID:    p.Roots[0].ID,
					Path:      p.Roots[0].Path,
				}},
			},
		}
		rep, rErr := exec.Run(t.Context(), leg)
		testutil.FailErr(t, "cold "+tc.name, rErr)
		if len(rep.Hits) < tc.wantMinHits {
			t.Fatalf("cold %s hits=%d want >=%d", tc.name, len(rep.Hits), tc.wantMinHits)
		}
		coldReports[tc.name] = rep
	}

	for _, tc := range cases {
		leg := search.PlanLeg{
			Symbol: &search.SymbolPlanLeg{
				Name:   tc.query,
				Query:  search.TextExpr{Text: tc.query},
				Flags:  search.MatchFlags{CaseSensitive: tc.caseSensitive},
				Cap:    20,
				Budget: search.BudgetComplete,
				Roots: []search.CodeRoot{{
					ProjectID: p.ID,
					RootID:    p.Roots[0].ID,
					Path:      p.Roots[0].Path,
				}},
			},
		}
		var warmRep search.ExecutorReport
		testutil.WaitFor(t, "warm "+tc.name, func() bool {
			rep, rErr := exec.Run(t.Context(), leg)
			if rErr != nil || rep.Symbol.FilesOutlined != 0 {
				return false
			}
			warmRep = rep
			return true
		})
		coldRep := coldReports[tc.name]
		if len(warmRep.Hits) != len(coldRep.Hits) {
			t.Fatalf("%s hit count mismatch: warm=%d cold=%d", tc.name, len(warmRep.Hits), len(coldRep.Hits))
		}
		for i := range coldRep.Hits {
			if warmRep.Hits[i].ID != coldRep.Hits[i].ID {
				t.Fatalf("%s rank[%d] mismatch: warm=%s cold=%s", tc.name, i, warmRep.Hits[i].ID, coldRep.Hits[i].ID)
			}
			if len(warmRep.Hits[i].TitleHighlights) != len(coldRep.Hits[i].TitleHighlights) {
				t.Fatalf("%s highlights[%d] count mismatch: warm=%+v cold=%+v", tc.name, i, warmRep.Hits[i].TitleHighlights, coldRep.Hits[i].TitleHighlights)
			}
			for j := range coldRep.Hits[i].TitleHighlights {
				if warmRep.Hits[i].TitleHighlights[j] != coldRep.Hits[i].TitleHighlights[j] {
					t.Fatalf("%s highlight[%d][%d] mismatch: warm=%+v cold=%+v", tc.name, i, j, warmRep.Hits[i].TitleHighlights[j], coldRep.Hits[i].TitleHighlights[j])
				}
			}
		}
	}
}
