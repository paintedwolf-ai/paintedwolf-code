package search

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type discoveryMetricsCapture struct {
	mu               sync.Mutex
	indexedPlans     int64
	indexedFrontiers int64
	entries          int64
	logical          int64
	hasLogical       bool
}

func (c *discoveryMetricsCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *discoveryMetricsCapture) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *discoveryMetricsCapture) WithGroup(string) slog.Handler            { return c }
func (c *discoveryMetricsCapture) Handle(_ context.Context, record slog.Record) error {
	if record.Message != "command discovery completed" {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Value.Kind() != slog.KindInt64 {
			return true
		}
		switch attr.Key {
		case "indexed_plans":
			c.indexedPlans += attr.Value.Int64()
		case "indexed_frontiers":
			c.indexedFrontiers += attr.Value.Int64()
		case "entries":
			c.entries += attr.Value.Int64()
		case "logical_entries":
			c.logical += attr.Value.Int64()
			c.hasLogical = true
		}
		return true
	})
	return nil
}

func (c *discoveryMetricsCapture) snapshotAndReset() (indexedPlans, entries, logical int64, hasLogical bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	indexedPlans, entries, logical, hasLogical = c.indexedPlans, c.entries, c.logical, c.hasLogical
	c.indexedPlans, c.indexedFrontiers, c.entries, c.logical, c.hasLogical = 0, 0, 0, 0, false
	return indexedPlans, entries, logical, hasLogical
}

func (c *discoveryMetricsCapture) snapshotFullAndReset() (indexedPlans, indexedFrontiers, entries, logical int64, hasLogical bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	indexedPlans, indexedFrontiers, entries, logical, hasLogical = c.indexedPlans, c.indexedFrontiers, c.entries, c.logical, c.hasLogical
	c.indexedPlans, c.indexedFrontiers, c.entries, c.logical, c.hasLogical = 0, 0, 0, 0, false
	return indexedPlans, indexedFrontiers, entries, logical, hasLogical
}

func installDiscoveryMetricsCapture(t *testing.T) *discoveryMetricsCapture {
	t.Helper()
	cap := &discoveryMetricsCapture{}
	prev := slog.Default()
	slog.SetDefault(slog.New(cap))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return cap
}

type lazyBoundaryScopes struct {
	dirs []string
}

func (s lazyBoundaryScopes) Catalog(_ context.Context, root string) *sourcescope.Scope {
	return sourcescope.New(root, sourcescope.Options{
		Plane: sourcescope.Plane{BoundaryDirectories: s.dirs},
	})
}

func TestFinding3IndexedDisplayPathCompleteness(t *testing.T) {
	files := map[string]string{
		"target.go":            "package root\n",
		"sub/target.go":        "package sub\n",
		"sub/nested/target.go": "package nested\n",
		"sub/nested/other.txt": "plain\n",
		"decoy/alpha.go":       "package decoy\n",
	}
	h := newHarness(t, files)
	cat := warmWatchedCatalog(t, h)
	cap := installDiscoveryMetricsCapture(t)

	rootBase := filepath.Base(h.root)
	cases := []struct {
		name string
		cwd  string
		argv []string
	}{
		{
			name: "find_abs_operand_display_prefix",
			cwd:  ".",
			argv: []string{"find", h.root, "-path", filepath.ToSlash(h.root) + "/*target.go"},
		},
		{
			name: "find_abs_operand_partial_display_prefix",
			cwd:  ".",
			argv: []string{"find", h.root, "-path", "*/" + rootBase + "/*target.go"},
		},
		{
			name: "find_dot_spelling_display_prefix",
			cwd:  ".",
			argv: []string{"find", "././sub", "-path", "././sub/*target.go"},
		},
		{
			name: "find_nested_cwd_dot_operand",
			cwd:  "sub/nested",
			argv: []string{"find", ".", "-path", "./*target.go"},
		},
		{
			name: "find_trailing_slash_operand",
			cwd:  ".",
			argv: []string{"find", "sub/", "-path", "sub/*target.go"},
		},
		{
			name: "rg_abs_operand_anchored_display_prefix",
			cwd:  ".",
			argv: []string{"rg", "--files", "-g", "**/" + rootBase + "/**/*target.go", h.root},
		},
		{
			name: "rg_abs_operand_anchored_sub_display_prefix",
			cwd:  ".",
			argv: []string{"rg", "--files", "-g", "**/" + rootBase + "/sub/*target.go", h.root},
		},
		{
			name: "rg_dot_spelling_anchored_display_prefix",
			cwd:  ".",
			argv: []string{"rg", "--files", "-g", "././sub/*target.go", "./././sub"},
		},
		{
			name: "rg_nested_cwd_root_relative",
			cwd:  "sub",
			argv: []string{"rg", "--files", "-g", "nested/target.go", "."},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.cwd = tc.cwd
			t.Cleanup(func() { h.cwd = "." })
			cap.snapshotAndReset()
			offRun, _ := assertParity(t, h, cat, tc.name, tc.argv...)
			if strings.TrimSpace(offRun.stdout) == "" {
				t.Fatalf("%s: expected non-empty positive match for %v", tc.name, tc.argv)
			}
			indexedPlans, _, _, _ := cap.snapshotAndReset()
			if indexedPlans == 0 {
				t.Fatalf("%s: expected indexed plan to run for %v, got indexedPlans=0", tc.name, tc.argv)
			}
		})
	}
}

func TestFinding4IndexedFindMixedCaseCompleteness(t *testing.T) {
	files := map[string]string{
		"FooBar":      "root match\n",
		"foobar":      "lower\n",
		"FOOBAR":      "upper\n",
		"fooBaz":      "other prefix\n",
		"sub/FooBar":  "nested match\n",
		"sub/foobar":  "nested lower\n",
		"Café":        "unicode upper\n",
		"café":        "unicode lower\n",
		"decoy/x.txt": "decoy\n",
		"decoy/y.txt": "decoy\n",
		"decoy/z.txt": "decoy\n",
	}
	h := newHarness(t, files)
	cat := warmWatchedCatalog(t, h)
	cap := installDiscoveryMetricsCapture(t)

	cases := []struct {
		name         string
		argv         []string
		pageSize     int
		wantIndexed  bool
		wantNonEmpty bool
	}{
		{
			name:         "iname_prefix_then_name_exact",
			argv:         []string{"find", ".", "-iname", "foo*", "-name", "FooBar"},
			wantIndexed:  true,
			wantNonEmpty: true,
		},
		{
			name:         "name_exact_then_iname_prefix",
			argv:         []string{"find", ".", "-name", "FooBar", "-iname", "foo*"},
			wantIndexed:  true,
			wantNonEmpty: true,
		},
		{
			name:         "iname_prefix_then_name_exact_paged",
			argv:         []string{"find", ".", "-iname", "foo*", "-name", "FooBar"},
			pageSize:     1,
			wantIndexed:  true,
			wantNonEmpty: true,
		},
		{
			name:         "iname_exact_then_name_prefix",
			argv:         []string{"find", ".", "-iname", "foobar", "-name", "Foo*"},
			wantIndexed:  true,
			wantNonEmpty: true,
		},
		{
			name:         "name_prefix_then_iname_exact",
			argv:         []string{"find", ".", "-name", "Foo*", "-iname", "foobar"},
			wantIndexed:  true,
			wantNonEmpty: true,
		},
		{
			name:         "iname_prefix_then_name_exact_with_path_conjunction",
			argv:         []string{"find", ".", "-iname", "foo*", "-name", "FooBar", "-path", "*/sub/*"},
			wantIndexed:  true,
			wantNonEmpty: true,
		},
		{
			name:         "non_ascii_iname_prefix_then_name_exact",
			argv:         []string{"find", ".", "-iname", "café*", "-name", "Café"},
			wantIndexed:  false, // non-ASCII case-insensitive may safely fall back or run indexed
			wantNonEmpty: true,
		},
		{
			name:         "non_ascii_name_exact_then_iname_prefix",
			argv:         []string{"find", ".", "-name", "Café", "-iname", "café*"},
			wantIndexed:  false,
			wantNonEmpty: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h.owners.indexedPageSize = tc.pageSize
			t.Cleanup(func() { h.owners.indexedPageSize = 0 })
			cap.snapshotAndReset()
			offRun, _ := assertParity(t, h, cat, tc.name, tc.argv...)
			if tc.wantNonEmpty && strings.TrimSpace(offRun.stdout) == "" {
				t.Fatalf("%s: expected non-empty positive match for %v", tc.name, tc.argv)
			}
			indexedPlans, _, _, _ := cap.snapshotAndReset()
			if tc.wantIndexed && indexedPlans == 0 {
				t.Fatalf("%s: expected indexed plan to run for %v, got indexedPlans=0", tc.name, tc.argv)
			}
		})
	}
}

func TestFinding10TraversalBudgetsMixedLazyAndFrontierPaths(t *testing.T) {
	t.Run("lazy_dependency_subtree_measured_coverage", func(t *testing.T) {
		files := map[string]string{
			"a.go":                   "package a\n",
			"b.go":                   "package b\n",
			"src/c.go":               "package src\n",
			"node_modules/pkg1/a.js": "1\n",
			"node_modules/pkg1/b.js": "2\n",
			"node_modules/pkg1/c.js": "3\n",
			"node_modules/pkg2/d.js": "4\n",
			"node_modules/pkg2/e.js": "5\n",
			"node_modules/pkg2/f.js": "6\n",
			"z.go":                   "package z\n",
		}
		h := newHarness(t, files)
		repochangetest.Acquire(t)
		repochangetest.Watch(t, h.root)
		cat := discoveryCatalog(t)
		cat.SetScopes(lazyBoundaryScopes{dirs: []string{"node_modules"}})
		root := sourcecatalog.Root{ID: h.tc.Source.Roots[0].ID, Path: h.root}
		AwaitSearchIndex(t, cat, h.tc.Identity.ProjectID, root)

		// Prove the mixed path is reachable with measured coverage: node_modules
		// is a live frontier (not a whole-subtree fallback) while SubtreeEntryCount
		// still reports measured=true.
		it, status, err := cat.Trees.OpenPathCandidates(t.Context(), h.tc.Identity.ProjectID, root, 0, sourcecatalog.PathCandidateQuery{
			Scope:         sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true},
			SubtreePrefix: ".",
		})
		testutil.FailErr(t, "open candidates", err)
		defer func() { _ = it.Close() }()
		if status.State != sourcecatalog.StateReady || coversWholeSubtree(it.Frontier(), ".") || len(it.Frontier()) != 1 || it.Frontier()[0].Path != "node_modules" {
			t.Fatalf("expected ready catalog with single node_modules lazy frontier, got state=%s frontiers=%+v", status.State, it.Frontier())
		}
		cnt, measured, err := it.SubtreeEntryCount(t.Context())
		testutil.FailErr(t, "subtree count", err)
		if !measured {
			t.Fatalf("expected measured=true on lazy-boundary root (count=%d)", cnt)
		}

		// Unlimited mixed run must use the indexed plan and count each logical
		// entry once (matching ordinary logical_entries without subtracting
		// unindexed frontier visits from indexed entries).
		cap := installDiscoveryMetricsCapture(t)
		h.owners.overrides = nil
		h.owners.Catalog = cat
		h.owners.PlanMode = PlanModeForceOff
		cap.snapshotAndReset()
		offRun := h.exec("", "find", ".", "-name", "*.js")
		_, _, offLogical, _ := cap.snapshotAndReset()
		h.owners.PlanMode = PlanModeForceOn
		onRun := h.exec("", "find", ".", "-name", "*.js")
		onPlans, _, onLogical, hasLogical := cap.snapshotAndReset()
		h.owners.PlanMode = PlanModeAuto
		if offRun.stdout != onRun.stdout || offRun.result != onRun.result {
			t.Fatalf("unlimited lazy parity mismatch: off=%q on=%q", offRun.stdout, onRun.stdout)
		}
		if onPlans < 1 {
			t.Fatalf("expected unlimited lazy mixed run to use indexed plan, got indexed_plans=%d", onPlans)
		}
		if !hasLogical || onLogical != offLogical {
			t.Fatalf("unlimited lazy logical_entries = %d (has=%v), want ordinary %d", onLogical, hasLogical, offLogical)
		}

		// Exercise find and rg -uu across limits below, at, and above the ordinary crossing.
		for _, argv := range [][]string{
			{"find", ".", "-name", "*.js"},
			{"rg", "--files", "-uu"},
		} {
			for _, limit := range []int64{4, 7, 10, 14, 15, 16, 20, 25} {
				h.owners.overrides = map[string]int64{"traversal_visits": limit}
				assertParity(t, h, cat, "lazy_"+argv[0], argv...)
			}
			h.owners.overrides = nil
		}
	})

	t.Run("multiple_operands_and_maxdepth_under_limits", func(t *testing.T) {
		files := map[string]string{
			"d1/a.go":     "1\n",
			"d1/b.go":     "2\n",
			"d1/sub/c.go": "3\n",
			"d2/d.go":     "4\n",
			"d2/e.go":     "5\n",
			"d2/sub/f.go": "6\n",
		}
		h := newHarness(t, files)
		cat := warmWatchedCatalog(t, h)
		for _, argv := range [][]string{
			{"find", "d1", "d2", "-name", "*.go"},
			{"find", ".", "-maxdepth", "1", "-name", "*.go"},
			{"find", ".", "-maxdepth", "2", "-name", "*.go"},
			{"rg", "--files", "d1", "d2"},
		} {
			for _, limit := range []int64{2, 4, 6, 8, 10, 12, 16} {
				h.owners.overrides = map[string]int64{"traversal_visits": limit}
				assertParity(t, h, cat, "multi_"+argv[0], argv...)
			}
			h.owners.overrides = nil
		}
	})

	t.Run("partially_overlapping_dirty_frontier_under_limits", func(t *testing.T) {
		files := map[string]string{
			"a.go":   "1\n",
			"b/x.go": "2\n",
			"b/y.go": "3\n",
			"c/z.go": "4\n",
			"d/w.go": "5\n",
		}
		h := newHarness(t, files)
		cat := warmWatchedCatalog(t, h)
		// Mutate b/ on disk and invalidate b in the catalog so b/ is
		// deterministically a partially overlapping invalidated frontier with
		// extra live files regardless of filesystem mtime granularity.
		for _, extra := range []string{"b/e1.go", "b/e2.go", "b/e3.go", "b/e4.go", "b/e5.go"} {
			abs := filepath.Join(h.root, filepath.FromSlash(extra))
			testutil.FailErr(t, "write extra", os.WriteFile(abs, []byte("extra\n"), 0o644))
		}
		cat.InvalidateRoot(h.root, "b")
		for _, argv := range [][]string{
			{"find", ".", "-name", "*.go"},
			{"rg", "--files"},
		} {
			for _, limit := range []int64{4, 6, 8, 10, 12, 14, 18} {
				h.owners.overrides = map[string]int64{"traversal_visits": limit}
				assertParity(t, h, cat, "dirty_"+argv[0], argv...)
			}
			h.owners.overrides = nil
		}
	})
}

func TestRgFilesNoMatchExitStatus(t *testing.T) {
	h := newHarness(t, map[string]string{
		"a.go":     "package a\n",
		"sub/b.go": "package sub\n",
	})
	cat := warmWatchedCatalog(t, h)
	cap := installDiscoveryMetricsCapture(t)

	// Zero matches must exit 1 with empty stdout/stderr on both ordinary and indexed paths.
	cap.snapshotAndReset()
	offNoMatch, onNoMatch := assertParity(t, h, cat, "rg_files_nomatch", "rg", "--files", "-g", "*zzz*")
	if offNoMatch.result.Status != 1 || offNoMatch.stdout != "" || offNoMatch.stderr != "" {
		t.Fatalf("rg --files -g '*zzz*': status=%d stdout=%q stderr=%q, want status=1 empty output",
			offNoMatch.result.Status, offNoMatch.stdout, offNoMatch.stderr)
	}
	if onNoMatch.result.Status != 1 {
		t.Fatalf("indexed rg --files -g '*zzz*' status=%d, want 1", onNoMatch.result.Status)
	}
	if indexedPlans, _, _, _ := cap.snapshotAndReset(); indexedPlans < 1 {
		t.Fatalf("expected indexed plan for rg --files -g '*zzz*', got indexedPlans=%d", indexedPlans)
	}

	// Non-empty matches must exit 0.
	cap.snapshotAndReset()
	offMatch, _ := assertParity(t, h, cat, "rg_files_match", "rg", "--files", "-g", "*.go")
	if offMatch.result.Status != 0 || offMatch.stdout != "a.go\nsub/b.go\n" || offMatch.stderr != "" {
		t.Fatalf("rg --files -g '*.go': status=%d stdout=%q stderr=%q", offMatch.result.Status, offMatch.stdout, offMatch.stderr)
	}
	if indexedPlans, _, _, _ := cap.snapshotAndReset(); indexedPlans < 1 {
		t.Fatalf("expected indexed plan for rg --files -g '*.go', got indexedPlans=%d", indexedPlans)
	}
}

func TestFinding3RgLongDisplayPrefixIndependentOfFind(t *testing.T) {
	h := newHarness(t, map[string]string{
		"sub/a.go":   "package sub\n",
		"sub/b.txt":  "plain\n",
		"other/c.go": "package other\n",
	})
	cat := warmWatchedCatalog(t, h)
	cap := installDiscoveryMetricsCapture(t)

	// Two trailing segments of the absolute temp root (e.g.
	// "TestFinding3RgLongDisplayPrefixIndependentOfFind.../001") are strictly
	// longer than the leaf literal "a.go" (4 bytes), so an unfixed rg planner
	// that selects the longest display literal queries a display-only string
	// absent from root-relative catalog paths and omits sub/a.go.
	displayOnly := filepath.Base(filepath.Dir(h.root)) + "/" + filepath.Base(h.root)
	if len(displayOnly) <= len("a.go") {
		t.Fatalf("expected display-only prefix %q longer than leaf a.go", displayOnly)
	}
	argv := []string{"rg", "--files", "-g", "**/" + displayOnly + "/**/*a.go", h.root}
	cap.snapshotAndReset()
	offRun, _ := assertParity(t, h, cat, "rg_long_display_only_prefix", argv...)
	if !strings.Contains(offRun.stdout, "/sub/a.go\n") {
		t.Fatalf("expected positive match for sub/a.go in %q", offRun.stdout)
	}
	if indexedPlans, _, _, _ := cap.snapshotAndReset(); indexedPlans < 1 {
		t.Fatalf("expected indexed plan to run for %v, got indexedPlans=%d", argv, indexedPlans)
	}
}

func TestFinding10MultibyteParentFrontierLimitEdges(t *testing.T) {
	files := map[string]string{
		"a.go":               "package a\n",
		"z_before/f.go":      "package z\n",
		"é/a/deep.go":        "package ea\n",
		"é/m/f1.js":          "1\n",
		"é/m/f2.js":          "2\n",
		"é/m/f3.js":          "3\n",
		"é/z/child.go":       "package ez\n",
		"é/z/nested/leaf.go": "package ez\n",
		"Ω_after/later.go":   "package omega\n",
	}
	h := newHarness(t, files)
	repochangetest.Acquire(t)
	repochangetest.Watch(t, h.root)
	cat := discoveryCatalog(t)
	cat.SetScopes(lazyBoundaryScopes{dirs: []string{"m"}})
	root := sourcecatalog.Root{ID: h.tc.Source.Roots[0].ID, Path: h.root}
	AwaitSearchIndex(t, cat, h.tc.Identity.ProjectID, root)

	// Positive control: prove that a measured indexed plan actually reached the
	// live é/m frontier (indexed_plans >= 1 and indexed_frontiers >= 1) and
	// matched ordinary logical_entries on both find and rg --files -uu.
	cap := installDiscoveryMetricsCapture(t)
	for _, argv := range [][]string{
		{"find", ".", "-name", "*.js"},
		{"rg", "--files", "-uu"},
	} {
		h.owners.overrides = nil
		h.owners.Catalog = cat
		h.owners.PlanMode = PlanModeForceOff
		cap.snapshotFullAndReset()
		offRun := h.exec("", argv...)
		_, _, _, offLogical, _ := cap.snapshotFullAndReset()

		h.owners.PlanMode = PlanModeForceOn
		onRun := h.exec("", argv...)
		onPlans, onFrontiers, _, onLogical, hasLogical := cap.snapshotFullAndReset()
		h.owners.PlanMode = PlanModeAuto

		if offRun.stdout != onRun.stdout || offRun.result != onRun.result {
			t.Fatalf("multibyte positive control parity mismatch for %v: off=%q on=%q", argv, offRun.stdout, onRun.stdout)
		}
		if onPlans < 1 || onFrontiers < 1 {
			t.Fatalf("multibyte positive control for %v: indexed_plans=%d indexed_frontiers=%d, want both >= 1", argv, onPlans, onFrontiers)
		}
		if !hasLogical || onLogical != offLogical {
			t.Fatalf("multibyte positive control for %v: logical_entries=%d (has=%v), want ordinary %d", argv, onLogical, hasLogical, offLogical)
		}
	}

	for _, argv := range [][]string{
		{"find", ".", "-name", "*.js"},
		{"find", ".", "-name", "*.go"},
		{"rg", "--files", "-uu"},
	} {
		for _, limit := range []int64{4, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 22} {
			h.owners.overrides = map[string]int64{"traversal_visits": limit}
			assertParity(t, h, cat, "multibyte_"+argv[0], argv...)
		}
		h.owners.overrides = nil
	}
}

func TestWalkerChargeLogicalOverflowSaturates(t *testing.T) {
	w := &walker{
		maximum:        math.MaxInt64,
		logicalVisited: math.MaxInt64 - 5,
	}
	err := w.chargeLogical(10)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.CommandLimitExceeded {
		t.Fatalf("chargeLogical overflow err = %v, want COMMAND_LIMIT_EXCEEDED", err)
	}
	observed, ok := reject.Data["observed"].(int64)
	if !ok || observed != math.MaxInt64 {
		t.Fatalf("chargeLogical overflow observed = %v (%T), want math.MaxInt64 (%d)", reject.Data["observed"], reject.Data["observed"], int64(math.MaxInt64))
	}
	if w.logicalVisited != math.MaxInt64 {
		t.Fatalf("w.logicalVisited = %d, want math.MaxInt64", w.logicalVisited)
	}
}
