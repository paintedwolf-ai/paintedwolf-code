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
			charged, measured, decls, sites, err := graph.MeasureFileSummary(t.Context(), p, f, src, []graph.File{f})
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

// A16 cache-key context check: two contexts with identical file bytes AND the
// same first module name ("pkg.mod") must produce distinct summaryContext keys
// because all module names and the import root are part of the payload.
// Control: keying by pk.moduleNames(f)[0] only fails this test.
func TestSummaryContextKeyDistinguishesSameFirstModuleName(t *testing.T) {
	body := []byte("def target():\n    return 1\n")
	digest := fmt.Sprintf("%x", sha256.Sum256(body))
	f1 := graph.File{Path: "pkg/mod.py", Lang: "python", Size: int64(len(body)), Digest: digest}
	inv1 := []graph.File{
		{Path: "pkg/__init__.py", Lang: "python"},
		f1,
	}
	f2 := graph.File{Path: "src/pkg/mod.py", Lang: "python", Size: int64(len(body)), Digest: digest}
	inv2 := []graph.File{
		{Path: "src/pkg/__init__.py", Lang: "python"},
		f2,
	}
	ctx1 := graph.SummaryContextForTest(f1, inv1)
	ctx2 := graph.SummaryContextForTest(f2, inv2)
	if ctx1 == ctx2 {
		t.Fatalf("summaryContext collided for same first module name pkg.mod under different import roots/module lists: %q == %q", ctx1, ctx2)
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
			files, err := tc.files.Files(t.Context())
			testutil.FailErr(t, "list files", err)
			contents := make(map[string][]byte, len(files))
			for _, f := range files {
				contents[f.Path] = []byte(tc.files[f.Path])
			}
			sumOut, err := graph.SummarizeAndBindForTest(t.Context(), p, files, contents)
			testutil.FailErr(t, "summarize and bind", err)
			if tc.wantDeferredExact >= 0 && sumOut.DeferredCount != tc.wantDeferredExact {
				t.Fatalf("DeferredCount=%d, want %d", sumOut.DeferredCount, tc.wantDeferredExact)
			}
			if tc.wantDeferredMin > 0 && sumOut.DeferredCount < tc.wantDeferredMin {
				t.Fatalf("DeferredCount=%d, want >= %d", sumOut.DeferredCount, tc.wantDeferredMin)
			}

			cache := graph.NewCacheWithBudget(nil)
			defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
			src := graph.NewSourceWithBudget(cache, tc.files, p, nil)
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
				t.Fatalf("calls mismatch\nfull: %+v\nsum:  %+v", fullCalls, sumCalls)
			}

			fullDefs := map[graph.SummaryDefRow]int{}
			for _, row := range fullSnap.Tables["definitions"] {
				fullDefs[graph.SummaryDefRow{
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
				t.Fatalf("definitions mismatch\nfull: %+v\nsum:  %+v", fullDefs, sumDefs)
			}

			fullUnres := map[string]int{}
			for _, row := range fullSnap.Tables["unresolved_calls"] {
				fullUnres[row[3].(string)]++
			}
			if !maps.Equal(fullUnres, sumOut.Unresolved) {
				t.Fatalf("unresolved counts mismatch\nfull: %+v\nsum:  %+v", fullUnres, sumOut.Unresolved)
			}
		})
	}
}
