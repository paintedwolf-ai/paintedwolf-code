package graph_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

type memView map[string]string

func (m memView) Identity() graph.Identity {
	return graph.Identity{RootID: "graph-test-root", Label: "sample", SnapshotID: "1", Visibility: "owner"}
}
func (m memView) Validate(context.Context) error { return nil }
func (m memView) Files(context.Context) ([]graph.File, error) {
	paths := slices.Sorted(maps.Keys(m))
	files := make([]graph.File, 0, len(paths))
	for _, p := range paths {
		lang := filekind.LanguageForPath(p)
		if lang == "" {
			continue
		}
		src := []byte(m[p])
		files = append(files, graph.File{
			Path:   p,
			Lang:   lang,
			Size:   int64(len(src)),
			Digest: fmt.Sprintf("%x", sha256.Sum256(src)),
		})
	}
	return files, nil
}
func (m memView) Read(_ context.Context, f graph.File) ([]byte, error) {
	return []byte(m[f.Path]), nil
}

type versionedMemView struct {
	memView
	rootID string
	snapID string
}

func (v versionedMemView) Identity() graph.Identity {
	return graph.Identity{RootID: v.rootID, Label: "sample", SnapshotID: v.snapID, Visibility: "owner"}
}

// Measure the actual fileSummary retained bytes (including structs, slice backing
// arrays, parameter/argument shapes, and strings) against fileSummary.bytes() for
// every supported grammar sample.
func TestFileSummaryMeasuredBytesAcrossAllGrammars(t *testing.T) {
	p := sourceparse.New()
	if len(grammar.Samples) == 0 {
		t.Fatal("grammar.Samples is empty")
	}
	for _, s := range grammar.Samples {
		t.Run(s.Lang, func(t *testing.T) {
			src := []byte(s.Text)
			f := graph.File{
				Path:   s.Path,
				Lang:   s.Lang,
				Size:   int64(len(src)),
				Digest: fmt.Sprintf("%x", sha256.Sum256(src)),
			}
			charged, measured, decls, sites, err := graph.MeasureFileSummary(t.Context(), p, f, src)
			testutil.FailErr(t, "measure file summary", err)
			if measured <= 0 {
				t.Fatalf("%s: expected positive measured bytes, got %d", s.Lang, measured)
			}
			if charged < measured {
				t.Fatalf("%s: fileSummary.bytes()=%d undercharges measured=%d bytes (decls=%d sites=%d)", s.Lang, charged, measured, decls, sites)
			}
			t.Logf("%-14s charged=%5d measured=%5d decls=%2d sites=%2d ratio=%.2f", s.Lang, charged, measured, decls, sites, float64(charged)/float64(measured))
		})
	}
}

// Exercise non-Python fileSummary payloads directly (re-exports, re-export cycles,
// parameter/argument shape narrowing across declaration orders, static members,
// Go same-package functions, and Rust local mod staying local) against full analysis,
// without enabling production non-Python streaming.
func TestNonPythonSummaryPayloadsMatchFullAnalysis(t *testing.T) {
	cases := []struct {
		name              string
		files             memView
		wantDeferredMin   int
		wantDeferredExact int // >=0 to assert exact DeferredCount
	}{
		{
			name: "js_reexport_chain",
			files: memView{
				"real.js":   "export function run() { return 1 }\n",
				"index.js":  "export { run } from './real.js';\n",
				"caller.js": "import { run } from './index.js';\nexport function g() { return run() }\n",
			},
			wantDeferredMin:   1,
			wantDeferredExact: -1,
		},
		{
			name: "js_reexport_cycle",
			files: memView{
				"a.js":      "export { f } from './b.js';\n",
				"b.js":      "export { f } from './a.js';\n",
				"caller.js": "import { f } from './a.js';\nexport function g() { return f() }\n",
			},
			wantDeferredMin:   1,
			wantDeferredExact: -1,
		},
		{
			name: "ql_overload_order_a",
			files: memView{
				"a.ql": "predicate f(int x) { x = 1 }\npredicate f(int x, int y) { x = y }\npredicate g() { f(1) }\n",
			},
			wantDeferredExact: 0,
		},
		{
			name: "ql_overload_order_b",
			files: memView{
				"a.ql": "predicate f(int x, int y) { x = y }\npredicate f(int x) { x = 1 }\npredicate g() { f(1) }\n",
			},
			wantDeferredExact: 0,
		},
		{
			name: "swift_overload_labels",
			files: memView{
				"a.swift": "func f(other x: Int) -> Int { x }\nfunc f(label x: Int) -> Int { x }\nfunc g() -> Int { f(label: 1) }\n",
			},
			wantDeferredExact: 0,
		},
		{
			name: "cpp_overload_literal",
			files: memView{
				"a.cpp": "namespace A {\nint f(double x) { return 0; }\nint f(int x) { return x; }\n}\nint g() { return A::f(1); }\n",
			},
			wantDeferredExact: 0,
		},
		{
			name: "java_static_member",
			files: memView{
				"pkg/B.java": "package pkg;\npublic class B { public static int f() { return 1; } }\n",
				"A.java":     "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			},
			wantDeferredMin:   1,
			wantDeferredExact: -1,
		},
		{
			name: "go_same_package",
			files: memView{
				"interp/a.go": "package interp\nfunc f() int { return 1 }\n",
				"interp/b.go": "package interp\nfunc g() int { return f() }\n",
			},
			wantDeferredMin:   1,
			wantDeferredExact: -1,
		},
		{
			name: "rust_local_mod_stays_local",
			files: memView{
				"m.rs": "mod inner { pub fn f() -> i32 { 1 } }\nuse inner::f;\nfn g() -> i32 { f() }\n",
			},
			wantDeferredExact: 0,
		},
	}

	p := sourceparse.New()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sumCache := graph.NewCacheWithBudget(nil)
			defer func() { testutil.FailErr(t, "close summary cache", sumCache.Close()) }()
			sumOut, err := graph.SummarizeAndBindForTest(t.Context(), sumCache, tc.files, p)
			testutil.FailErr(t, "summarize and bind", err)
			if tc.wantDeferredExact >= 0 && sumOut.DeferredCount != tc.wantDeferredExact {
				t.Fatalf("DeferredCount=%d, want %d", sumOut.DeferredCount, tc.wantDeferredExact)
			}
			if tc.wantDeferredMin > 0 && sumOut.DeferredCount < tc.wantDeferredMin {
				t.Fatalf("DeferredCount=%d, want >= %d", sumOut.DeferredCount, tc.wantDeferredMin)
			}

			compareSummaryWithFull(t, tc.name, p, tc.files, sumOut)
		})
	}
}

func compareSummaryWithFull(t *testing.T, label string, p graph.Parser, v graph.View, sumOut graph.SummaryBindOut) {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	src := graph.NewSourceWithBudget(cache, v, p, nil)
	defer func() { testutil.FailErr(t, "close source", src.Close()) }()
	fullSnap, err := src.Load(t.Context(), []string{"calls", "definitions", "unresolved_calls"})
	testutil.FailErr(t, "load full", err)

	fullCalls := map[graph.SummaryCallRow]int{}
	for _, row := range fullSnap.Tables["calls"] {
		r := graph.SummaryCallRow{
			Caller:    row[0].(string),
			Callee:    row[1].(string),
			Path:      row[2].(string),
			Line:      row[3].(int64),
			SiteID:    row[5].(string),
			CallerID:  row[6].(string),
			CalleeID:  row[7].(string),
			Col:       row[8].(int64),
			ResultUse: row[9].(string),
			Lang:      row[10].(string),
		}
		if ret, ok := row[4].(int64); ok {
			r.ReturnedSet = true
			r.Returned = ret
		}
		fullCalls[r]++
	}
	sumCalls := map[graph.SummaryCallRow]int{}
	for _, r := range sumOut.Calls {
		sumCalls[r]++
	}
	if !maps.Equal(fullCalls, sumCalls) {
		t.Fatalf("%s calls mismatch\nfull: %+v\nsum:  %+v", label, fullCalls, sumCalls)
	}

	fullDefs := map[graph.SummaryDefRow]int{}
	for _, row := range fullSnap.Tables["definitions"] {
		fullDefs[graph.SummaryDefRow{
			ID:            row[0].(string),
			Name:          row[1].(string),
			QualifiedName: row[2].(string),
			Kind:          row[3].(string),
			Path:          row[4].(string),
			Line:          row[5].(int64),
			Col:           row[6].(int64),
			Lang:          row[7].(string),
		}]++
	}
	sumDefs := map[graph.SummaryDefRow]int{}
	for _, d := range sumOut.Defs {
		sumDefs[d]++
	}
	if !maps.Equal(fullDefs, sumDefs) {
		t.Fatalf("%s definitions mismatch\nfull: %+v\nsum:  %+v", label, fullDefs, sumDefs)
	}

	fullUnres := map[string]int{}
	for _, row := range fullSnap.Tables["unresolved_calls"] {
		fullUnres[row[3].(string)]++
	}
	if !maps.Equal(fullUnres, sumOut.Unresolved) {
		t.Fatalf("%s unresolved counts mismatch\nfull: %+v\nsum:  %+v", label, fullUnres, sumOut.Unresolved)
	}
}

type cacheReuseStep struct {
	snapID         string
	files          memView
	wantHitDelta   uint64
	wantMissDelta  uint64
	wantCallCount  int
	wantCalleePath string
}

type cacheReuseCase struct {
	name              string
	steps             []cacheReuseStep
	wantIDChangeSteps [2]int // indices of two steps whose bound CalleeID must differ
}

var cacheReuseCases = []cacheReuseCase{
	{
		name: "js_reexport_reuse_and_rebind",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"real.js":   "export function run() { return 1 }\n",
					"index.js":  "export { run } from './real.js';\n",
					"caller.js": "import { run } from './index.js';\nexport function g() { return run() }\n",
				},
				wantHitDelta:   0,
				wantMissDelta:  3,
				wantCallCount:  1,
				wantCalleePath: "caller.js",
			},
			{
				// caller.js and index.js are unchanged (must hit readSummary cache);
				// real.js shifts run() to line 2 so bound CalleeID changes.
				snapID: "2",
				files: memView{
					"real.js":   "export function helper() { return 0 }\nexport function run() { return 2 }\n",
					"index.js":  "export { run } from './real.js';\n",
					"caller.js": "import { run } from './index.js';\nexport function g() { return run() }\n",
				},
				wantHitDelta:   2,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "caller.js",
			},
			{
				// caller.js and index.js still unchanged (hit cache); real.js drops run().
				snapID: "3",
				files: memView{
					"real.js":   "export function other() { return 3 }\n",
					"index.js":  "export { run } from './real.js';\n",
					"caller.js": "import { run } from './index.js';\nexport function g() { return run() }\n",
				},
				wantHitDelta:  2,
				wantMissDelta: 1,
				wantCallCount: 0,
			},
		},
		wantIDChangeSteps: [2]int{0, 1},
	},
	{
		name: "java_static_overload_reuse_and_rebind",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"pkg/B.java": "package pkg;\npublic class B { public static int f() { return 1; } }\n",
					"A.java":     "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
				},
				wantHitDelta:   0,
				wantMissDelta:  2,
				wantCallCount:  1,
				wantCalleePath: "A.java",
			},
			{
				// A.java unchanged (must hit readSummary cache); pkg/B.java adds a
				// competing overload so reused deferred call becomes unresolved.
				snapID: "2",
				files: memView{
					"pkg/B.java": "package pkg;\npublic class B {\n  public static int f() { return 1; }\n  public static int f(int x) { return x; }\n}\n",
					"A.java":     "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
				},
				wantHitDelta:  1,
				wantMissDelta: 1,
				wantCallCount: 0,
			},
			{
				// A.java unchanged (hits cache); pkg/B.java keeps a single overload on a new line.
				snapID: "3",
				files: memView{
					"pkg/B.java": "package pkg;\npublic class B {\n  public static int pad() { return 0; }\n  public static int f() { return 2; }\n}\n",
					"A.java":     "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
				},
				wantHitDelta:   1,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "A.java",
			},
		},
		wantIDChangeSteps: [2]int{0, 2},
	},
	{
		name: "ql_overload_reuse_with_surrounding_change",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"a.ql":     "predicate f(int x) { x = 1 }\npredicate f(int x, int y) { x = y }\npredicate g() { f(1) }\n",
					"other.ql": "predicate h() { 1 = 1 }\n",
				},
				wantHitDelta:   0,
				wantMissDelta:  2,
				wantCallCount:  1,
				wantCalleePath: "a.ql",
			},
			{
				// a.ql unchanged (hits readSummary cache) while surrounding file changes.
				snapID: "2",
				files: memView{
					"a.ql":     "predicate f(int x) { x = 1 }\npredicate f(int x, int y) { x = y }\npredicate g() { f(1) }\n",
					"other.ql": "predicate h2() { 2 = 2 }\n",
				},
				wantHitDelta:   1,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "a.ql",
			},
			{
				// other.ql unchanged (hits cache); a.ql reverses overload order so CalleeID changes.
				snapID: "3",
				files: memView{
					"a.ql":     "predicate f(int x, int y) { x = y }\npredicate f(int x) { x = 1 }\npredicate g() { f(1) }\n",
					"other.ql": "predicate h2() { 2 = 2 }\n",
				},
				wantHitDelta:   1,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "a.ql",
			},
		},
		wantIDChangeSteps: [2]int{0, 2},
	},
	{
		name: "swift_overload_reuse_with_surrounding_change",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"a.swift":     "func f(label x: Int) -> Int { x }\nfunc f(other x: Int) -> Int { x }\nfunc g() -> Int { f(label: 1) }\n",
					"other.swift": "func h() -> Int { 1 }\n",
				},
				wantHitDelta:   0,
				wantMissDelta:  2,
				wantCallCount:  1,
				wantCalleePath: "a.swift",
			},
			{
				snapID: "2",
				files: memView{
					"a.swift":     "func f(label x: Int) -> Int { x }\nfunc f(other x: Int) -> Int { x }\nfunc g() -> Int { f(label: 1) }\n",
					"other.swift": "func h2() -> Int { 2 }\n",
				},
				wantHitDelta:   1,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "a.swift",
			},
			{
				snapID: "3",
				files: memView{
					"a.swift":     "func f(other x: Int) -> Int { x }\nfunc f(label x: Int) -> Int { x }\nfunc g() -> Int { f(label: 1) }\n",
					"other.swift": "func h2() -> Int { 2 }\n",
				},
				wantHitDelta:   1,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "a.swift",
			},
		},
		wantIDChangeSteps: [2]int{0, 2},
	},
	{
		name: "cpp_overload_reuse_with_surrounding_change",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"a.cpp":     "namespace A {\nint f(int x) { return x; }\nint f(double x) { return 0; }\n}\nint g() { return A::f(1); }\n",
					"other.cpp": "int h() { return 1; }\n",
				},
				wantHitDelta:   0,
				wantMissDelta:  2,
				wantCallCount:  1,
				wantCalleePath: "a.cpp",
			},
			{
				snapID: "2",
				files: memView{
					"a.cpp":     "namespace A {\nint f(int x) { return x; }\nint f(double x) { return 0; }\n}\nint g() { return A::f(1); }\n",
					"other.cpp": "int h2() { return 2; }\n",
				},
				wantHitDelta:   1,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "a.cpp",
			},
			{
				snapID: "3",
				files: memView{
					"a.cpp":     "namespace A {\nint f(double x) { return 0; }\nint f(int x) { return x; }\n}\nint g() { return A::f(1); }\n",
					"other.cpp": "int h2() { return 2; }\n",
				},
				wantHitDelta:   1,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "a.cpp",
			},
		},
		wantIDChangeSteps: [2]int{0, 2},
	},
	{
		// Only the added file is read when a package begins elsewhere.
		name: "python_names_follow_the_packages",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"src/pkg/a.py":        "def f(): return 1\n",
					"src/pkg/m.py":        "from .a import f\ndef g(): return f()\n",
					"src/pkg/__init__.py": "# package\n",
				},
				wantHitDelta:   0,
				wantMissDelta:  3,
				wantCallCount:  1,
				wantCalleePath: "src/pkg/m.py",
			},
			{
				snapID: "2",
				files: memView{
					"src/pkg/a.py": "def f(): return 1\n",
					"src/pkg/m.py": "from .a import f\ndef g(): return f()\n",
				},
				wantHitDelta:   2,
				wantMissDelta:  0,
				wantCallCount:  1,
				wantCalleePath: "src/pkg/m.py",
			},
			{
				snapID: "3",
				files: memView{
					"src/pkg/a.py":        "def f(): return 1\n",
					"src/pkg/m.py":        "from .a import f\ndef g(): return f()\n",
					"src/pkg/__init__.py": "# package\n",
					"src/__init__.py":     "# package\n",
				},
				wantHitDelta:   3,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "src/pkg/m.py",
			},
		},
		wantIDChangeSteps: [2]int{0, 1},
	},
	{
		// An import that leaves its package binds once the package reaches further.
		name: "python_import_above_the_package",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"src/x.py":            "def f(): return 1\n",
					"src/pkg/m.py":        "from ..x import f\ndef g(): return f()\n",
					"src/pkg/__init__.py": "# package\n",
				},
				wantHitDelta:  0,
				wantMissDelta: 3,
				wantCallCount: 0,
			},
			{
				snapID: "2",
				files: memView{
					"src/x.py":            "def f(): return 1\n",
					"src/pkg/m.py":        "from ..x import f\ndef g(): return f()\n",
					"src/pkg/__init__.py": "# package\n",
					"src/__init__.py":     "# package\n",
				},
				wantHitDelta:   3,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "src/pkg/m.py",
			},
			{
				snapID: "3",
				files: memView{
					"src/x.py":            "def f(): return 2\n",
					"src/pkg/m.py":        "from ..x import f\ndef g(): return f()\n",
					"src/pkg/__init__.py": "# package\n",
					"src/__init__.py":     "# package\n",
				},
				wantHitDelta:   3,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "src/pkg/m.py",
			},
		},
		wantIDChangeSteps: [2]int{1, 2},
	},
	{
		// crate:: names the directory of the nearest crate entry.
		name: "rust_paths_follow_the_crate",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"src/net/a.rs": "pub fn f() -> i32 { 1 }\n",
					"src/net/m.rs": "use crate::a::f;\npub fn g() -> i32 { f() }\n",
					"src/lib.rs":   "pub const N: i32 = 1;\n",
				},
				wantHitDelta:  0,
				wantMissDelta: 3,
				wantCallCount: 0,
			},
			{
				snapID: "2",
				files: memView{
					"src/net/a.rs":   "pub fn f() -> i32 { 1 }\n",
					"src/net/m.rs":   "use crate::a::f;\npub fn g() -> i32 { f() }\n",
					"src/net/lib.rs": "pub const N: i32 = 1;\n",
				},
				wantHitDelta:   2,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "src/net/m.rs",
			},
			{
				snapID: "3",
				files: memView{
					"src/net/a.rs":   "pub fn f() -> i32 { 2 }\n",
					"src/net/m.rs":   "use crate::a::f;\npub fn g() -> i32 { f() }\n",
					"src/net/lib.rs": "pub const N: i32 = 1;\n",
				},
				wantHitDelta:   2,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "src/net/m.rs",
			},
		},
		wantIDChangeSteps: [2]int{1, 2},
	},
	{
		// super:: cannot leave the crate.
		name: "rust_path_above_the_crate",
		steps: []cacheReuseStep{
			{
				snapID: "1",
				files: memView{
					"src/b.rs":       "pub fn f() -> i32 { 1 }\n",
					"src/net/m.rs":   "use super::super::b::f;\npub fn g() -> i32 { f() }\n",
					"src/net/lib.rs": "pub const N: i32 = 1;\n",
				},
				wantHitDelta:  0,
				wantMissDelta: 3,
				wantCallCount: 0,
			},
			{
				snapID: "2",
				files: memView{
					"src/b.rs":     "pub fn f() -> i32 { 1 }\n",
					"src/net/m.rs": "use super::super::b::f;\npub fn g() -> i32 { f() }\n",
					"src/lib.rs":   "pub const N: i32 = 1;\n",
				},
				wantHitDelta:   2,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "src/net/m.rs",
			},
			{
				snapID: "3",
				files: memView{
					"src/b.rs":     "pub fn f() -> i32 { 2 }\n",
					"src/net/m.rs": "use super::super::b::f;\npub fn g() -> i32 { f() }\n",
					"src/lib.rs":   "pub const N: i32 = 1;\n",
				},
				wantHitDelta:   2,
				wantMissDelta:  1,
				wantCallCount:  1,
				wantCalleePath: "src/net/m.rs",
			},
		},
		wantIDChangeSteps: [2]int{1, 2},
	},
}

// A16: Exercise actual Cache.readSummary reuse for re-export and overload
// variations without changing production eligibility. Unchanged files must hit
// the summary cache (verified by ModuleHits/ModuleMisses deltas) while changed
// surrounding declarations re-bind to updated target identities, matching fresh
// summary and full analysis on every call/definition field and bound identity.
func TestSummariesAreReusedWhenOnlyOtherFilesChange(t *testing.T) {
	p := sourceparse.New()
	for _, tc := range cacheReuseCases {
		t.Run(tc.name, func(t *testing.T) {
			warmCache := graph.NewCacheWithBudget(nil)
			defer func() { testutil.FailErr(t, "close warm cache", warmCache.Close()) }()
			rootID := "reuse-" + tc.name
			calleeIDs := make([]string, len(tc.steps))
			for i, st := range tc.steps {
				v := versionedMemView{memView: st.files, rootID: rootID, snapID: st.snapID}

				// Fresh summary cache for this snapshot.
				freshCache := graph.NewCacheWithBudget(nil)
				freshOut, err := graph.SummarizeAndBindForTest(t.Context(), freshCache, v, p)
				testutil.FailErr(t, "fresh summarize", err)
				testutil.FailErr(t, "close fresh cache", freshCache.Close())

				// Warm shared cache across snapshots: guard against silent rebuilds.
				before := warmCache.Stats()
				warmOut, err := graph.SummarizeAndBindForTest(t.Context(), warmCache, v, p)
				testutil.FailErr(t, "warm summarize", err)
				after := warmCache.Stats()
				gotHits := after.ModuleHits - before.ModuleHits
				gotMisses := after.ModuleMisses - before.ModuleMisses
				wantHits := st.wantHitDelta + uint64(len(st.files))
				if gotHits != wantHits || gotMisses != st.wantMissDelta {
					t.Fatalf("step %d (%s): ModuleHits delta=%d (want %d), ModuleMisses delta=%d (want %d)",
						i, st.snapID, gotHits, wantHits, gotMisses, st.wantMissDelta)
				}
				if len(warmOut.Calls) != st.wantCallCount {
					t.Fatalf("step %d: got %d calls, want %d (%+v)", i, len(warmOut.Calls), st.wantCallCount, warmOut.Calls)
				}
				if st.wantCallCount > 0 {
					for _, c := range warmOut.Calls {
						if c.Path == st.wantCalleePath {
							calleeIDs[i] = c.CalleeID
						}
					}
					if calleeIDs[i] == "" {
						t.Fatalf("step %d: missing bound CalleeID for %s", i, st.wantCalleePath)
					}
				}
				// Compare fresh and warm against full analysis (including bound identities).
				compareSummaryWithFull(t, fmt.Sprintf("%s/step%d/fresh", tc.name, i), p, v, freshOut)
				compareSummaryWithFull(t, fmt.Sprintf("%s/step%d/warm", tc.name, i), p, v, warmOut)
			}
			a, b := tc.wantIDChangeSteps[0], tc.wantIDChangeSteps[1]
			if calleeIDs[a] == "" || calleeIDs[b] == "" || calleeIDs[a] == calleeIDs[b] {
				t.Fatalf("expected bound CalleeID to change between step %d (%q) and step %d (%q)", a, calleeIDs[a], b, calleeIDs[b])
			}
		})
	}
}
