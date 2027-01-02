package sourceapi

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/search"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	catalogtest "github.com/lycaon/lycaon/internal/testsetup/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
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

	// Watch the path the project attaches, so the settled watch is the one
	// its declaration proofs consult even where the temp dir is a link.
	root := fspath.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "write alpha.go", os.WriteFile(filepath.Join(root, "alpha.go"),
		[]byte("package p\n\ntype ColdToWarmTarget struct{}\n\nfunc ColdToWarmHelper() {}\n"), 0o600))
	testutil.FailErr(t, "write beta.go", os.WriteFile(filepath.Join(root, "beta.go"),
		[]byte("package p\n\nfunc ColdToWarmTarget() {}\n"), 0o600))

	// Give the cold and warm routes identical spellings in different cohorts.
	for _, rel := range []string{"node_modules/pkg/lib.go", ".private/item.go", "visible.go"} {
		file := filepath.Join(root, filepath.FromSlash(rel))
		testutil.FailErr(t, "create cohort", os.MkdirAll(filepath.Dir(file), 0o755))
		testutil.FailErr(t, "write cohort", os.WriteFile(file, []byte("package p\nfunc ScopedDeclaration() {}\n"), 0o600))
	}

	repochangetest.Watch(t, root)
	testutil.WaitFor(t, "watcher coverage complete", func() bool {
		cov := repochange.Coverage(root)
		return cov.Watching && cov.Complete && !cov.Faulted
	})

	reg := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), reg, root)
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "release root", sourcecatalog.Process().Trees.ReleaseTreeRoot(context.Background(), p.Roots[0].Path))
	})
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

	checkExpandedDeclarations(t, exec, leg, false)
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
	checkExpandedDeclarations(t, exec, leg, true)
}

// One file that cannot be used takes away its own declarations only, and asking
// again reads nothing until a file changes.
func TestIndexedSymbolsSurviveUnusableFiles(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)
	root := fspath.CanonicalPath(t.TempDir())
	large := strings.Repeat("// padding\n", 5<<20/len("// padding\n"))
	for rel, body := range map[string]string{
		"good.go":   "package p\n\nfunc UsableGood() {}\n",
		"broken.go": "package p\n\nfunc UsableBefore() {}\n\nfunc (\n",
		"huge.go":   "package p\n\nfunc UsableHuge() {}\n" + large,
		"video.bin": "\x00\x01" + large,
	} {
		testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600))
	}
	repochangetest.Watch(t, root)
	reg := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), reg, root)
	testutil.FailErr(t, "create project", err)
	catalogRoot := sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}
	t.Cleanup(func() {
		testutil.FailErr(t, "release root", sourcecatalog.Process().Trees.ReleaseTreeRoot(context.Background(), catalogRoot.Path))
	})
	testutil.FailErr(t, "await index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, catalogRoot))

	exec := NewSymbolExecutor(reg)
	leg := search.PlanLeg{Symbol: &search.SymbolPlanLeg{
		Name: "Usable", Query: search.TextExpr{Text: "Usable"}, Cap: 20, Budget: search.BudgetComplete,
		Roots: []search.CodeRoot{{ProjectID: p.ID, RootID: catalogRoot.ID, Path: catalogRoot.Path}},
	}}
	ask := func() (search.ExecutorReport, []string) {
		report, err := exec.Run(t.Context(), leg)
		testutil.FailErr(t, "symbol search", err)
		paths := make([]string, len(report.Hits))
		for i, hit := range report.Hits {
			paths[i] = hit.Path
		}
		slices.Sort(paths)
		return report, paths
	}
	live, _ := ask()
	if live.Symbol.FilesOutlined == 0 {
		t.Fatal("the first request did not read the files")
	}
	var report search.ExecutorReport
	var paths []string
	testutil.WaitFor(t, "the declaration index answers", func() bool {
		report, paths = ask()
		return report.Symbol.FilesOutlined == 0
	})
	if want := []string{"broken.go", "good.go"}; !slices.Equal(paths, want) {
		t.Fatalf("hits = %v, want %v", paths, want)
	}
	if !reflect.DeepEqual(report.Hits, live.Hits) {
		t.Fatalf("index answered %+v, reading the files answered %+v", report.Hits, live.Hits)
	}
	if got := skippedFiles(report); !slices.Equal(got, []string{"broken.go", "huge.go"}) {
		t.Fatalf("issues = %+v, want broken.go and huge.go", report.Issues)
	}

	scanned := workcount.For("catalog_declaration_files_scanned")
	before := scanned.Count(catalogRoot.ID)
	for range 3 {
		if again, paths := ask(); again.Symbol.FilesOutlined != 0 || len(paths) != 2 {
			t.Fatalf("asked again: hits = %v, files outlined = %d", paths, again.Symbol.FilesOutlined)
		}
	}
	// Even a warm that somebody asks for reads nothing.
	sourcecatalog.Process().Trees.WarmDeclarations(t.Context(), p.ID, catalogRoot,
		sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true}, projectsource.DefaultDeclarationExtractor())
	testutil.WaitFor(t, "the index is idle", func() bool {
		again, _ := ask()
		return again.Symbol.FilesOutlined == 0
	})
	if got := scanned.Count(catalogRoot.ID) - before; got != 0 {
		t.Fatalf("scanned %d unchanged files again", got)
	}
}

// skippedFiles names the files whose declarations the answer does not all know.
func skippedFiles(report search.ExecutorReport) (paths []string) {
	for _, issue := range report.Issues {
		if issue.Reason != search.IssueFilesSkipped {
			continue
		}
		for line := range strings.Lines(issue.Message) {
			path, _, _ := strings.Cut(line, ": ")
			paths = append(paths, path)
		}
	}
	return paths
}

// A name in the damaged part of a file is not reported as absent: the answer
// names the file, whether the files or the index gave it, until it is repaired.
func TestSymbolInDamagedPartLeavesTheFileOpen(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)
	root := fspath.CanonicalPath(t.TempDir())
	file := filepath.Join(root, "part.go")
	const whole = "package p\n\nfunc UsableBefore() {}\n\n"
	testutil.FailErr(t, "write damaged", os.WriteFile(file, []byte(whole+"func (UsableLost\n"), 0o600))
	repochangetest.Watch(t, root)
	reg := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), reg, root)
	testutil.FailErr(t, "create project", err)
	catalogRoot := sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}
	t.Cleanup(func() {
		testutil.FailErr(t, "release root", sourcecatalog.Process().Trees.ReleaseTreeRoot(context.Background(), catalogRoot.Path))
	})
	testutil.FailErr(t, "await index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, catalogRoot))
	exec := NewSymbolExecutor(reg)
	ask := func(name string) search.ExecutorReport {
		report, err := exec.Run(t.Context(), search.PlanLeg{Symbol: &search.SymbolPlanLeg{
			Name: name, Query: search.TextExpr{Text: name}, Cap: 20, Budget: search.BudgetComplete,
			Roots: []search.CodeRoot{{ProjectID: p.ID, RootID: catalogRoot.ID, Path: catalogRoot.Path}},
		}})
		testutil.FailErr(t, "symbol search", err)
		return report
	}
	check := func(form string) {
		t.Helper()
		for name, hits := range map[string]int{"UsableLost": 0, "UsableBefore": 1} {
			report := ask(name)
			if got := skippedFiles(report); len(report.Hits) != hits || !slices.Equal(got, []string{"part.go"}) {
				t.Errorf("%s: %s has %d hits and open files %v, want %d and part.go", form, name, len(report.Hits), got, hits)
			}
		}
	}
	check("reading the files")
	testutil.WaitFor(t, "the declaration index answers", func() bool { return ask("UsableLost").Symbol.FilesOutlined == 0 })
	check("the index")

	testutil.FailErr(t, "repair", os.WriteFile(file, []byte(whole+"func UsableLost() {}\n"), 0o600))
	testutil.WaitFor(t, "the index has the repaired file", func() bool {
		report := ask("UsableLost")
		return report.Symbol.FilesOutlined == 0 && len(report.Hits) == 1 && len(skippedFiles(report)) == 0
	})
}

// What an answer leaves out is said the same way whether the files or the index
// gave it, and one reason never hides another.
func TestIndexNamesTheGapsThatTheFilesHave(t *testing.T) {
	functions := func(name string, count int) string {
		var text strings.Builder
		text.WriteString("package p\n")
		for i := range count {
			fmt.Fprintf(&text, "\nfunc %s%d() {}\n", name, i)
		}
		return text.String()
	}
	const damaged = "function UsableBefore() {}\nfunction UsableLost(a, = b) {}\nfunction UsableAfter() {}\n"
	for _, tc := range []struct {
		name    string
		files   map[string]string
		query   string
		hits    int
		limited bool
		skipped []string
	}{
		{"damaged script", map[string]string{"part.tsx": damaged}, "UsableLost", 0, false, []string{"part.tsx"}},
		{"damaged style", map[string]string{"part.scss": "@mixin UsableLost($a, {\n}\n@mixin UsableAfter() {\n}\n"}, "UsableLost", 0, false, []string{"part.scss"}},
		{"cut beside a damaged file", map[string]string{"many.go": functions("Usable", 30), "part.go": "package p\n\nfunc UsableBefore() {}\n\nfunc (\n"}, "Usable", 20, true, []string{"part.go"}},
		{"end of a long file", map[string]string{"long.go": functions("Usable", 2500)}, "Usable2400", 1, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfgDir := t.TempDir()
			t.Setenv("LYCAON_CONFIG_DIR", cfgDir)
			t.Setenv("XDG_CONFIG_HOME", cfgDir)
			t.Setenv("HOME", cfgDir)
			root := fspath.CanonicalPath(t.TempDir())
			for rel, body := range tc.files {
				testutil.FailErr(t, "write "+rel, os.WriteFile(filepath.Join(root, rel), []byte(body), 0o600))
			}
			repochangetest.Watch(t, root)
			reg := projecttest.NewRegistry(t)
			p, err := projecttest.CreateWithRoot(t.Context(), reg, root)
			testutil.FailErr(t, "create project", err)
			catalogRoot := sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}
			testutil.FailErr(t, "await index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, catalogRoot))
			exec := NewSymbolExecutor(reg)
			ask := func() search.ExecutorReport {
				report, err := exec.Run(t.Context(), search.PlanLeg{Symbol: &search.SymbolPlanLeg{
					Name: tc.query, Query: search.TextExpr{Text: tc.query}, Cap: 20, Budget: search.BudgetComplete,
					Roots: []search.CodeRoot{{ProjectID: p.ID, RootID: catalogRoot.ID, Path: catalogRoot.Path}},
				}})
				testutil.FailErr(t, "symbol search", err)
				return report
			}
			check := func(form string, report search.ExecutorReport) {
				t.Helper()
				limited := slices.ContainsFunc(report.Issues, func(issue search.Issue) bool { return issue.Reason == search.IssueResultLimit })
				if len(report.Hits) != tc.hits || limited != tc.limited || !slices.Equal(skippedFiles(report), tc.skipped) {
					t.Errorf("%s: %d hits, cut %v, open files %v; want %d, %v, %v",
						form, len(report.Hits), limited, skippedFiles(report), tc.hits, tc.limited, tc.skipped)
				}
			}
			live := ask()
			if live.Symbol.FilesOutlined == 0 {
				t.Fatal("the first request did not read the files")
			}
			check("reading the files", live)
			var indexed search.ExecutorReport
			testutil.WaitFor(t, "the declaration index answers", func() bool {
				indexed = ask()
				return indexed.Symbol.FilesOutlined == 0
			})
			check("the index", indexed)
		})
	}
}

func checkExpandedDeclarations(t *testing.T, exec *SymbolExecutor, base search.PlanLeg, warm bool) {
	t.Helper()
	for _, tc := range []struct {
		path              string
		include, negative bool
		want              string
	}{
		{"node_modules/pkg/lib.go", false, false, "node_modules/pkg/lib.go"},
		{".private/item.go", false, false, ".private/item.go"},
		{"node_modules/pkg/lib.go", true, false, "node_modules/pkg/lib.go"},
		{".private/item.go", true, false, ".private/item.go"},
		{".private/item.go", false, true, "visible.go"},
	} {
		if tc.negative && !warm {
			// Avoid warming the ordinary scope before its first request.
			continue
		}
		symbol := *base.Symbol
		symbol.Name = "ScopedDeclaration"
		symbol.Query = search.TextExpr{Text: symbol.Name}
		if tc.include {
			symbol.Flags.Include = []string{tc.path}
		} else {
			var path search.Node = search.FilterExpr{Field: "path", Value: tc.path}
			if tc.negative {
				path = search.NotExpr{Expr: path}
			}
			symbol.Query = search.AndExpr{Exprs: []search.Node{symbol.Query, path}}
		}
		leg := base
		leg.Symbol = &symbol
		report, err := exec.Run(t.Context(), leg)
		testutil.FailErr(t, "expanded declaration discovery", err)
		// A future broader inventory can also prove a positive hit. Only
		// the already-covered negative filter must take the warm path.
		if len(report.Hits) != 1 || report.Hits[0].Path != tc.want || tc.negative && report.Symbol.FilesOutlined != 0 {
			t.Fatalf("warm=%v request=%+v hits=%v files outlined=%d", warm, tc, report.Hits, report.Symbol.FilesOutlined)
		}
	}
}

// indexedSymbolLeg attaches a watched folder holding one file and returns a
// symbol search over it.
func indexedSymbolLeg(t *testing.T, content, query string, caseSensitive bool) (*SymbolExecutor, *search.SymbolPlanLeg) {
	t.Helper()
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	root := fspath.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "write config.go", os.WriteFile(filepath.Join(root, "config.go"), []byte(content), 0o600))
	repochangetest.ControlStream(t, root, repochange.SettleQuiet)
	repochangetest.Watch(t, root)
	testutil.WaitFor(t, "watcher coverage complete", func() bool {
		cov := repochange.Coverage(root)
		return cov.Watching && cov.Complete && !cov.Faulted
	})

	reg := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), reg, root)
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() {
		testutil.FailErr(t, "release root", sourcecatalog.Process().Trees.ReleaseTreeRoot(context.Background(), p.Roots[0].Path))
	})
	testutil.FailErr(t, "await index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}))
	return NewSymbolExecutor(reg), &search.SymbolPlanLeg{
		Name:   query,
		Query:  search.TextExpr{Text: query},
		Flags:  search.MatchFlags{CaseSensitive: caseSensitive},
		Cap:    20,
		Budget: search.BudgetComplete,
		Roots:  []search.CodeRoot{{ProjectID: p.ID, RootID: p.Roots[0].ID, Path: p.Roots[0].Path}},
	}
}

// awaitWarmDeclarations waits for the background scan a cold search started.
func awaitWarmDeclarations(t *testing.T, root search.CodeRoot) {
	t.Helper()
	ext := projectsource.DefaultDeclarationExtractor()
	testutil.WaitFor(t, "warm declarations", func() bool {
		res, err := sourcecatalog.Process().Trees.EnumerateDeclarations(t.Context(), sourcecatalog.DeclarationQuery{
			ProjectID: root.ProjectID,
			Root:      sourcecatalog.Root{ID: root.RootID, Path: root.Path},
			Scope:     sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true},
			Extractor: ext,
			WarmOnly:  true,
		})
		testutil.FailErr(t, "poll warm declarations", err)
		return !res.Incomplete
	})
}

func TestIndexedSymbolSearchCutOffIsPartialAndThenFinishes(t *testing.T) {
	for name, allocation := range map[string]search.SymbolAllocation{
		"lookup":     {Discovery: time.Nanosecond, Abbreviation: time.Hour, Outline: time.Hour},
		"signatures": {Discovery: time.Hour, Abbreviation: time.Hour, Outline: time.Nanosecond},
	} {
		t.Run(name, func(t *testing.T) {
			exec, leg := indexedSymbolLeg(t, "package p\n\nfunc ParseConfig() {}\nfunc ParseCfg() {}\n", "Parse", false)
			exec.legBudget = unboundedSymbolLegBudget
			run := func(want search.ResultStatus, hits int) {
				t.Helper()
				got, err := search.NewRouter(nil, nil, exec).Execute(t.Context(), &search.RoutedPlan{Symbol: leg}, 100)
				testutil.FailErr(t, "search", err)
				if got.Status != want || len(got.Hits) != hits {
					t.Fatalf("status=%s hits=%d issues=%+v, want %s with %d hits", got.Status, len(got.Hits), got.Issues, want, hits)
				}
			}
			run(search.ResultStatusComplete, 2)
			awaitWarmDeclarations(t, leg.Roots[0])

			exec.legBudget = func(ctx context.Context, _ search.SearchBudget) (context.Context, context.CancelFunc, search.SymbolAllocation) {
				legCtx, cancel := context.WithCancel(ctx)
				return legCtx, cancel, allocation
			}
			run(search.ResultStatusPartial, 0)
			exec.legBudget = unboundedSymbolLegBudget
			run(search.ResultStatusComplete, 2)
		})
	}
}

func TestSourceAPISymbolSearchIndexedMatchesLiveAbbreviationsRankingAndCase(t *testing.T) {
	cases := []struct {
		name          string
		query         string
		caseSensitive bool
		wantTitles    []string
	}{
		{
			name:       "abbreviation_only_pc",
			query:      "pc",
			wantTitles: []string{"ParseConfig", "ParseCfg", "MyParseCfgHelper"},
		},
		{
			name:       "mixed_contiguous_and_abbreviation",
			query:      "ParseCfg",
			wantTitles: []string{"ParseCfg", "MyParseCfgHelper", "ParseConfig"},
		},
		{
			name:          "case_sensitive_ParseCfg",
			query:         "ParseCfg",
			caseSensitive: true,
			wantTitles:    []string{"ParseCfg", "MyParseCfgHelper", "ParseConfig"},
		},
		{
			name:       "unicode_case_fold",
			query:      "café",
			wantTitles: []string{"CaféHandler"},
		},
	}

	t.Run("case_sensitivity_reaches_live_and_warm_search", func(t *testing.T) {
		const mixedCaseSrc = "package p\n\nfunc ParseCfg() {}\nfunc parsecfg() {}\n"
		for _, tc := range []struct {
			name          string
			caseSensitive bool
			wantLower     bool
		}{
			{name: "insensitive", caseSensitive: false, wantLower: true},
			{name: "sensitive", caseSensitive: true, wantLower: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				exec, symbol := indexedSymbolLeg(t, mixedCaseSrc, "ParseCfg", tc.caseSensitive)
				leg := search.PlanLeg{Symbol: symbol}

				coldRep, err := exec.Run(t.Context(), leg)
				testutil.FailErr(t, "cold "+tc.name, err)
				if coldRep.Symbol.FilesOutlined == 0 {
					t.Fatalf("cold %s unexpectedly outlined 0 files", tc.name)
				}
				awaitWarmDeclarations(t, symbol.Roots[0])
				warmRep, err := exec.Run(t.Context(), leg)
				testutil.FailErr(t, "warm "+tc.name, err)
				if warmRep.Symbol.FilesOutlined != 0 {
					t.Fatalf("warm %s outlined %d files, want 0", tc.name, warmRep.Symbol.FilesOutlined)
				}
				for _, run := range []struct {
					label string
					hits  []search.Hit
				}{{"cold", coldRep.Hits}, {"warm", warmRep.Hits}} {
					hasUpper, hasLower := false, false
					for _, h := range run.hits {
						if h.Title == "ParseCfg" {
							hasUpper = true
						}
						if h.Title == "parsecfg" {
							hasLower = true
						}
					}
					if !hasUpper || hasLower != tc.wantLower {
						t.Fatalf("%s %s hits=%+v, want ParseCfg=true parsecfg=%v", tc.name, run.label, run.hits, tc.wantLower)
					}
				}
			})
		}
	})

	// Isolate each case in its own root, config dir, and executor so the cold
	// control is guaranteed to execute live outlining (FilesOutlined > 0) before
	// comparing against complete warm indexed results (FilesOutlined == 0).
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			exec, symbol := indexedSymbolLeg(t,
				"package p\n\nfunc ParseConfig() {}\nfunc ParseCfg() {}\nfunc MyParseCfgHelper() {}\nfunc CaféHandler() {}\n",
				tc.query, tc.caseSensitive)
			leg := search.PlanLeg{Symbol: symbol}

			coldRep, err := exec.Run(t.Context(), leg)
			testutil.FailErr(t, "cold live "+tc.name, err)
			if coldRep.Symbol.FilesOutlined == 0 {
				t.Fatalf("cold %s unexpectedly outlined 0 files (not a live control)", tc.name)
			}
			if len(coldRep.Hits) != len(tc.wantTitles) {
				t.Fatalf("cold %s hits=%d want %d (%v)", tc.name, len(coldRep.Hits), len(tc.wantTitles), tc.wantTitles)
			}

			// Observe background warm completion directly on the declaration
			// store rather than repeatedly invoking SymbolExecutor.Run.
			awaitWarmDeclarations(t, symbol.Roots[0])

			warmRep, err := exec.Run(t.Context(), leg)
			testutil.FailErr(t, "warm "+tc.name, err)
			if warmRep.Symbol.FilesOutlined != 0 {
				t.Fatalf("warm %s outlined %d files, want 0", tc.name, warmRep.Symbol.FilesOutlined)
			}
			// Repeated query reuses completed warm inventory without re-outlining.
			warmRep2, err := exec.Run(t.Context(), leg)
			testutil.FailErr(t, "warm repeat "+tc.name, err)
			if warmRep2.Symbol.FilesOutlined != 0 || len(warmRep2.Hits) != len(warmRep.Hits) {
				t.Fatalf("warm repeat %s outlined=%d hits=%d, want 0 and %d", tc.name, warmRep2.Symbol.FilesOutlined, len(warmRep2.Hits), len(warmRep.Hits))
			}

			if len(warmRep.Hits) != len(coldRep.Hits) {
				t.Fatalf("%s hit count mismatch: warm=%d cold=%d", tc.name, len(warmRep.Hits), len(coldRep.Hits))
			}
			for i := range coldRep.Hits {
				if warmRep.Hits[i].ID != coldRep.Hits[i].ID || warmRep.Hits[i].Title != coldRep.Hits[i].Title {
					t.Fatalf("%s rank[%d] mismatch: warm=(%s,%s) cold=(%s,%s)",
						tc.name, i, warmRep.Hits[i].ID, warmRep.Hits[i].Title, coldRep.Hits[i].ID, coldRep.Hits[i].Title)
				}
				if warmRep.Hits[i].Title != tc.wantTitles[i] {
					t.Fatalf("%s title[%d]=%q want %q", tc.name, i, warmRep.Hits[i].Title, tc.wantTitles[i])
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
		})
	}
}

func TestSymbolSearchBrokenFileWarmsOnceAndRescansAfterChange(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", cfgDir)
	t.Setenv("XDG_CONFIG_HOME", cfgDir)
	t.Setenv("HOME", cfgDir)

	root := fspath.CanonicalPath(t.TempDir())
	testutil.FailErr(t, "write good.go", os.WriteFile(filepath.Join(root, "good.go"),
		[]byte("package p\n\nfunc BrokenFolderTarget() {}\n"), 0o600))
	brokenPath := filepath.Join(root, "broken.go")
	testutil.FailErr(t, "write broken.go", os.WriteFile(brokenPath,
		[]byte("package p\n\nfunc (\n"), 0o600))

	repochangetest.ControlStream(t, root, repochange.SettleQuiet)
	repochangetest.Watch(t, root)
	testutil.WaitFor(t, "watcher coverage complete", func() bool {
		cov := repochange.Coverage(root)
		return cov.Watching && cov.Complete && !cov.Faulted
	})

	reg := projecttest.NewRegistry(t)
	p, err := projecttest.CreateWithRoot(t.Context(), reg, root)
	testutil.FailErr(t, "create project", err)
	catRoot := sourcecatalog.Root{ID: p.Roots[0].ID, Path: p.Roots[0].Path}
	t.Cleanup(func() {
		testutil.FailErr(t, "release root", sourcecatalog.Process().Trees.ReleaseTreeRoot(context.Background(), catRoot.Path))
	})
	testutil.FailErr(t, "await index", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, catRoot))

	walks := workcount.For("catalog_declaration_tree_walks")
	catalogDiscs := workcount.For("catalog_declaration_catalog_discoveries")
	examined := workcount.For("catalog_declaration_rows_examined")
	scanCount := func() int64 {
		return walks.Count(catRoot.ID) + catalogDiscs.Count(catRoot.ID)
	}
	baseScans := scanCount()
	baseExamined := examined.Count(catRoot.ID)

	exec := NewSymbolExecutor(reg)
	leg := search.PlanLeg{
		Symbol: &search.SymbolPlanLeg{
			Name:   "BrokenFolderTarget",
			Query:  search.TextExpr{Text: "BrokenFolderTarget"},
			Cap:    20,
			Budget: search.BudgetComplete,
			Roots:  []search.CodeRoot{{ProjectID: p.ID, RootID: catRoot.ID, Path: catRoot.Path}},
		},
	}

	warmCheck := sourcecatalog.DeclarationQuery{
		ProjectID: p.ID,
		Root:      catRoot,
		Scope:     sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true},
		Name:      "__no_such_symbol__",
		Extractor: projectsource.DefaultDeclarationExtractor(),
		WarmOnly:  true,
	}
	awaitWarmEnd := func(step string) declindex.DeclarationResult {
		t.Helper()
		var last declindex.DeclarationResult
		testutil.WaitFor(t, step, func() bool {
			res, qErr := sourcecatalog.Process().Trees.EnumerateDeclarations(t.Context(), warmCheck)
			testutil.FailErr(t, step, qErr)
			last = res
			return !slices.Contains(res.IncompleteReasons, declindex.ReasonWarming)
		})
		return last
	}

	// Search 1 triggers a single background scan; no rows are read for that background scan.
	rep1, err := exec.Run(t.Context(), leg)
	testutil.FailErr(t, "first search", err)
	if len(rep1.Hits) != 1 {
		t.Fatalf("first search hits = %d, want 1", len(rep1.Hits))
	}
	res := awaitWarmEnd("first background scan finishes")
	if gotScans := scanCount() - baseScans; gotScans != 1 {
		t.Fatalf("first background scan count = %d, want 1", gotScans)
	}
	if !res.Incomplete || res.ScanCouldHelp() {
		t.Fatalf("after parse error: incomplete=%v scanCouldHelp=%v reasons=%v, want incomplete=true scanCouldHelp=false",
			res.Incomplete, res.ScanCouldHelp(), res.IncompleteReasons)
	}
	if gotExamined := examined.Count(catRoot.ID) - baseExamined; gotExamined != 0 {
		t.Fatalf("background scan examined %d rows before warm queries, want 0", gotExamined)
	}

	// Search 2 sees the lasting parse error and must NOT launch another background scan.
	rep2, err := exec.Run(t.Context(), leg)
	testutil.FailErr(t, "second search", err)
	if len(rep2.Hits) != 1 {
		t.Fatalf("second search hits = %d, want 1", len(rep2.Hits))
	}
	awaitWarmEnd("no background scan after second search")
	if gotScans := scanCount() - baseScans; gotScans != 1 {
		t.Fatalf("second search on unchanged broken file ran %d scans, want 1", gotScans)
	}

	// Changing the broken file invalidates coverage, so search 3 triggers one more scan.
	testutil.FailErr(t, "fix broken.go", os.WriteFile(brokenPath,
		[]byte("package p\n\nfunc BrokenFolderTargetFixed() {}\n"), 0o600))
	sourcecatalog.Process().InvalidateRoot(catRoot.Path, "broken.go")
	testutil.FailErr(t, "await index after fix", catalogtest.AwaitIndex(t.Context(), sourcecatalog.Process(), p.ID, catRoot))

	_, err = exec.Run(t.Context(), leg)
	testutil.FailErr(t, "third search after file change", err)
	awaitWarmEnd("second background scan finishes")
	if gotScans := scanCount() - baseScans; gotScans != 2 {
		t.Fatalf("third search scan count = %d, want 2", gotScans)
	}
	rep4, err := exec.Run(t.Context(), leg)
	testutil.FailErr(t, "warm search after fix", err)
	if len(rep4.Hits) != 2 || rep4.Symbol.FilesOutlined != 0 {
		t.Fatalf("warm search after fix: hits=%d filesOutlined=%d, want 2 hits with 0 outlined",
			len(rep4.Hits), rep4.Symbol.FilesOutlined)
	}
}
