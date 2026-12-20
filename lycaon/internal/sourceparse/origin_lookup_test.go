package sourceparse

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

type routeFixture struct {
	route           string
	lang            string
	scoped          bool
	ambiguousReason string
	expectedSet     string // expected origin_left_out set when declaringFile is left out
	declaringFile   string
	files           workspace
	competing       workspace // additional files adding a competing declaration (same name) or Python write
	unrelated       workspace // unrelated declaring + calling pair in another module/package/dir (A12)
	duplicate       workspace // second file claiming the same module name (A15 control)
}

func originRouteFixtures() []routeFixture {
	return []routeFixture{
		{
			route:           "module_import",
			lang:            "python",
			scoped:          false,
			ambiguousReason: "ambiguous_import",
			expectedSet:     "*",
			declaringFile:   "lib.py",
			files: workspace{
				"lib.py": "def f():\n    return 1\n",
				"app.py": "from lib import f as h\ndef g():\n    return h()\n",
			},
			competing: workspace{
				"lib/__init__.py": "def f(x):\n    return x\n",
			},
			unrelated: workspace{
				"other_lib.py": "def u():\n    return 2\n",
				"other_app.py": "from other_lib import u\ndef v():\n    return u()\n",
			},
			duplicate: workspace{
				"lib/__init__.py": "def f():\n    return 2\n",
			},
		},
		{
			route:           "module_import",
			lang:            "javascript",
			scoped:          true,
			ambiguousReason: "ambiguous_module",
			expectedSet:     "b",
			declaringFile:   "b.js",
			files: workspace{
				"b.js": "export function f() { return 1 }\n",
				"m.js": "import { f as h } from './b.js';\nexport function g() { return h() }\n",
			},
			unrelated: workspace{
				"u.js": "export function u() { return 2 }\n",
				"v.js": "import { u } from './u.js';\nexport function v() { return u() }\n",
			},
			duplicate: workspace{
				"b.ts": "export function f(): number { return 2 }\n",
			},
		},
		{
			route:           "module_import",
			lang:            "typescript",
			scoped:          true,
			ambiguousReason: "ambiguous_module",
			expectedSet:     "b",
			declaringFile:   "b.ts",
			files: workspace{
				"b.ts": "export function f(): number { return 1 }\n",
				"m.ts": "import { f as h } from './b.js';\nexport function g(): number { return h() }\n",
			},
			unrelated: workspace{
				"u.ts": "export function u(): number { return 2 }\n",
				"v.ts": "import { u } from './u.js';\nexport function v(): number { return u() }\n",
			},
			duplicate: workspace{
				"b.js": "export function f() { return 2 }\n",
			},
		},
		{
			route:           "reexport_chain",
			lang:            "javascript",
			scoped:          true,
			ambiguousReason: "ambiguous_module",
			expectedSet:     "b",
			declaringFile:   "b.js",
			files: workspace{
				"b.js":  "export function f() { return 1 }\n",
				"re.js": "export { f } from './b.js';\n",
				"m.js":  "import { f as h } from './re.js';\nexport function g() { return h() }\n",
			},
			unrelated: workspace{
				"u.js": "export function u() { return 2 }\n",
				"v.js": "import { u } from './u.js';\nexport function v() { return u() }\n",
			},
			duplicate: workspace{
				"b.ts": "export function f(): number { return 2 }\n",
			},
		},
		{
			route:           "reexport_chain",
			lang:            "typescript",
			scoped:          true,
			ambiguousReason: "ambiguous_module",
			expectedSet:     "b",
			declaringFile:   "b.ts",
			files: workspace{
				"b.ts":  "export function f(): number { return 1 }\n",
				"re.ts": "export { f } from './b.js';\n",
				"m.ts":  "import { f as h } from './re.js';\nexport function g(): number { return h() }\n",
			},
			unrelated: workspace{
				"u.ts": "export function u(): number { return 2 }\n",
				"v.ts": "import { u } from './u.js';\nexport function v(): number { return u() }\n",
			},
			duplicate: workspace{
				"b.js": "export function f() { return 2 }\n",
			},
		},
		{
			route:           "module_import",
			lang:            "go",
			scoped:          true,
			ambiguousReason: "ambiguous_import",
			expectedSet:     "example.b",
			declaringFile:   "example/b/lib.go",
			files: workspace{
				"example/b/lib.go": "package b\nfunc F() int { return 1 }\n",
				"m.go":             "package m\nimport b \"example/b\"\nfunc g() int { return b.F() }\n",
			},
			unrelated: workspace{
				"example/u/lib.go": "package u\nfunc U() int { return 2 }\n",
				"v.go":             "package v\nimport u \"example/u\"\nfunc w() int { return u.U() }\n",
			},
			duplicate: workspace{
				"example/b/extra.go": "package b\nfunc Other() int { return 2 }\n",
			},
		},
		{
			route:           "same_package",
			lang:            "go",
			scoped:          true,
			ambiguousReason: "incomplete_package",
			expectedSet:     "interp",
			declaringFile:   "interp/a.go",
			files: workspace{
				"interp/a.go": "package interp\nfunc f() int { return 1 }\n",
				"interp/b.go": "package interp\nfunc g() int { return f() }\n",
			},
			competing: workspace{
				"interp/c.go": "package interp\nfunc f(x int) int { return x }\n",
			},
			unrelated: workspace{
				"other/a.go": "package other\nfunc u() int { return 2 }\n",
				"other/b.go": "package other\nfunc v() int { return u() }\n",
			},
		},
		{
			route:           "module_import",
			lang:            "rust",
			scoped:          true,
			ambiguousReason: "ambiguous_import",
			expectedSet:     "b",
			declaringFile:   "b.rs",
			files: workspace{
				"b.rs": "pub fn f() -> i32 { 1 }\n",
				"m.rs": "use b::f as h;\nfn g() -> i32 { h() }\n",
			},
			unrelated: workspace{
				"u.rs": "pub fn u() -> i32 { 2 }\n",
				"v.rs": "use u::u as w;\nfn r() -> i32 { w() }\n",
			},
		},
		{
			route:           "module_import",
			lang:            "dart",
			scoped:          true,
			ambiguousReason: "ambiguous_import",
			expectedSet:     "b",
			declaringFile:   "b.dart",
			files: workspace{
				"b.dart": "int f() => 1;\n",
				"m.dart": "import 'b.dart' as b;\nint g() => b.f();\n",
			},
			unrelated: workspace{
				"u.dart": "int u() => 2;\n",
				"v.dart": "import 'u.dart' as u;\nint v() => u.u();\n",
			},
		},
		{
			route:         "declared_package",
			lang:          "java",
			scoped:        true,
			expectedSet:   "pkg",
			declaringFile: "pkg/B.java",
			files: workspace{
				"pkg/B.java": "package pkg;\npublic class B { public static int f() { return 1; } }\n",
				"A.java":     "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			},
			competing: workspace{
				"pkg/B2.java": "package pkg;\npublic class B { public static int f(int x) { return x; } }\n",
			},
			unrelated: workspace{
				"other/U.java": "package other;\npublic class U { public static int u() { return 2; } }\n",
				"V.java":       "import static other.U.u;\nclass V { int v() { return u(); } }\n",
			},
		},
		{
			route:         "declared_package",
			lang:          "c_sharp",
			scoped:        false,
			expectedSet:   "*",
			declaringFile: "B.cs",
			files: workspace{
				"B.cs": "class B { public static int F() => 1; }\n",
				"A.cs": "using X = B;\nclass A { int G() => X.F(); }\n",
			},
			competing: workspace{
				"B2.cs": "class B { public static int F(int x) => x; }\n",
			},
			unrelated: workspace{
				"U.cs": "class U { public static int W() => 2; }\n",
				"V.cs": "using Y = U;\nclass V { int R() => Y.W(); }\n",
			},
		},
		{
			route:         "declared_package",
			lang:          "kotlin",
			scoped:        true,
			expectedSet:   "pkg",
			declaringFile: "pkg/B.kt",
			files: workspace{
				"pkg/B.kt": "package pkg\nfun f() = 1\n",
				"A.kt":     "import pkg.f as h\nfun g() = h()\n",
			},
			competing: workspace{
				"pkg/B2.kt": "package pkg\nfun f(x: Int) = x\n",
			},
			unrelated: workspace{
				"other/U.kt": "package other\nfun u() = 2\n",
				"V.kt":       "import other.u as w\nfun v() = w()\n",
			},
		},
		{
			route:         "declared_package",
			lang:          "scala",
			scoped:        false,
			expectedSet:   "*",
			declaringFile: "B.scala",
			files: workspace{
				"B.scala": "package pkg\nobject B { def f() = 1 }\n",
				"A.scala": "import pkg.B.{f => h}\nobject A { def g() = h() }\n",
			},
			competing: workspace{
				"B2.scala": "package pkg\nobject B { def f(x: Int) = x }\n",
			},
			unrelated: workspace{
				"U.scala": "package other\nobject U { def u() = 2 }\n",
				"V.scala": "import other.U.{u => w}\nobject V { def v() = w() }\n",
			},
		},
		{
			route:         "declared_package",
			lang:          "php",
			scoped:        false,
			expectedSet:   "*",
			declaringFile: "b.php",
			files: workspace{
				"b.php": "<?php namespace B; function f() { return 1; }\n",
				"m.php": "<?php namespace M; use function B\\f as h; function g() { return h(); }\n",
			},
			competing: workspace{
				"b2.php": "<?php namespace B; function f($x) { return $x; }\n",
			},
			unrelated: workspace{
				"u.php": "<?php namespace U; function u() { return 2; }\n",
				"v.php": "<?php namespace V; use function U\\u as w; function r() { return w(); }\n",
			},
		},
		{
			route:         "declared_package",
			lang:          "elixir",
			scoped:        false,
			expectedSet:   "*",
			declaringFile: "b.ex",
			files: workspace{
				"b.ex": "defmodule B do\n  def f, do: 1\nend\n",
				"m.ex": "defmodule M do\n  alias B, as: C\n  def g, do: C.f()\nend\n",
			},
			competing: workspace{
				"b2.ex": "defmodule B do\n  def f(x), do: x\nend\n",
			},
			unrelated: workspace{
				"u.ex": "defmodule U do\n  def u, do: 2\nend\n",
				"v.ex": "defmodule V do\n  alias U, as: W\n  def r, do: W.u()\nend\n",
			},
		},
		{
			route:         "declared_package",
			lang:          "clojure",
			scoped:        false,
			expectedSet:   "*",
			declaringFile: "b.clj",
			files: workspace{
				"b.clj": "(ns b)\n(defn f [] 1)\n",
				"m.clj": "(ns m (:require [b :as b]))\n(defn g [] (b/f))\n",
			},
			competing: workspace{
				"b2.clj": "(ns b)\n(defn f [x] x)\n",
			},
			unrelated: workspace{
				"u.clj": "(ns u)\n(defn u [] 2)\n",
				"v.clj": "(ns v (:require [u :as u]))\n(defn r [] (u/u))\n",
			},
		},
		{
			route:         "child_module",
			lang:          "python",
			scoped:        false,
			expectedSet:   "*",
			declaringFile: "app/pkg/tools.py",
			files: workspace{
				"app/__init__.py":     "VERSION = 1\n",
				"app/pkg/__init__.py": "",
				"app/pkg/tools.py":    "def convert(): return 1\n",
				"app/pkg/use.py":      "from app.pkg import tools as t\ndef run(): return t.convert()\n",
			},
			competing: workspace{
				"mutator.py": "import app.pkg.tools as api\ndef change(): api.convert = changed\n",
			},
			unrelated: workspace{
				"other/__init__.py":     "VERSION = 1\n",
				"other/pkg/__init__.py": "",
				"other/pkg/util.py":     "def helper(): return 2\n",
				"other/pkg/call.py":     "from other.pkg import util as u\ndef go(): return u.helper()\n",
			},
		},
		{
			route:         "param_narrowing",
			lang:          "ql",
			scoped:        true,
			declaringFile: "a.ql",
			files: workspace{
				"a.ql": "predicate f(int x) { x = 1 } predicate f(int x, int y) { x = y } predicate g() { f(1) }",
			},
		},
		{
			route:         "param_narrowing",
			lang:          "swift",
			scoped:        true,
			declaringFile: "a.swift",
			files: workspace{
				"a.swift": "func f(label x: Int) -> Int { x }\nfunc f(other x: Int) -> Int { x }\nfunc g() -> Int { f(label: 1) }\n",
			},
		},
		{
			route:         "param_narrowing",
			lang:          "cpp",
			scoped:        true,
			declaringFile: "a.cpp",
			files: workspace{
				"a.cpp": "namespace A { int f(int x) { return x; } int f(double x) { return 0; } } int g() { return A::f(1); }\n",
			},
		},
	}
}

type partialView struct {
	workspace
	partial bool
}

func (p partialView) Files(ctx context.Context) ([]graph.File, error) {
	files, err := p.workspace.Files(ctx)
	if err != nil {
		return nil, err
	}
	if p.partial {
		return files, graph.ErrInventoryPartial
	}
	return files, nil
}

type visibilityView struct {
	workspace
	hidden map[string]bool
}

func (v visibilityView) PathVisible(f graph.File) bool {
	return !v.hidden[f.Path]
}

type leftOutDetail struct {
	Lang   string   `json:"lang"`
	Set    string   `json:"set"`
	Causes []string `json:"causes"`
	Paths  []string `json:"paths"`
	Count  int      `json:"count"`
}

func loadCallsSnapshot(t *testing.T, v graph.View, budget relation.Budget) relation.Snapshot {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
	src := graph.NewSourceWithBudget(cache, v, New(), budget)
	t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
	snap, err := src.Load(t.Context(), []string{"calls", "definitions", "unresolved_calls", "diagnostics", "coverage"})
	testutil.FailErr(t, "load snapshot", err)
	return snap
}

func callKeys(snap relation.Snapshot) map[string]bool {
	out := map[string]bool{}
	for _, row := range snap.Tables["calls"] {
		key := fmt.Sprintf("%v|%v|%v|%v|%v", row[0], row[1], row[2], row[3], row[9])
		out[key] = true
	}
	return out
}

func isSubset(sub, sup map[string]bool) []string {
	var extra []string
	for k := range sub {
		if !sup[k] {
			extra = append(extra, k)
		}
	}
	slices.Sort(extra)
	return extra
}

func oversizedCopy(w workspace, target string) workspace {
	out := maps.Clone(w)
	out[target] = out[target] + "\n" + strings.Repeat(" ", graph.MaxFileBytes)
	return out
}

func leftOutDiagnostics(snap relation.Snapshot) []leftOutDetail {
	var out []leftOutDetail
	for _, row := range snap.Tables["diagnostics"] {
		if row[0] != "origin_left_out" {
			continue
		}
		raw, _ := row[8].(string)
		var d leftOutDetail
		if err := json.Unmarshal([]byte(raw), &d); err == nil {
			out = append(out, d)
		}
	}
	return out
}

// A2: Leaving a file out (by size or by budget) never adds a calls row.
func TestLeavingFileOutNeverAddsCallRow(t *testing.T) {
	for _, fx := range originRouteFixtures() {
		variants := []struct {
			name  string
			files workspace
		}{{"base", fx.files}}
		if len(fx.competing) > 0 {
			merged := maps.Clone(fx.files)
			maps.Copy(merged, fx.competing)
			variants = append(variants, struct {
				name  string
				files workspace
			}{"competing", merged})
		}
		for _, v := range variants {
			t.Run(fx.route+"/"+fx.lang+"/"+v.name, func(t *testing.T) {
				fullSnap := loadCallsSnapshot(t, v.files, nil)
				fullCalls := callKeys(fullSnap)
				if v.name == "base" && len(fullCalls) == 0 {
					t.Fatalf("base fixture produced no calls rows")
				}
				paths := slices.Sorted(maps.Keys(v.files))
				for _, target := range paths {
					// Left out by size (oversized).
					ov := oversizedCopy(v.files, target)
					ovSnap := loadCallsSnapshot(t, ov, nil)
					if extra := isSubset(callKeys(ovSnap), fullCalls); len(extra) > 0 {
						t.Fatalf("oversized %s added call rows not in full set: %v (full=%v)", target, extra, fullCalls)
					}
					// Left out by budget: shrink the transient budget until at least one file is left out.
					for limit := int64(1 << 20); limit >= 16384; limit /= 2 {
						b := &capped{limit: limit}
						snap := loadCallsSnapshot(t, v.files, b)
						if extra := isSubset(callKeys(snap), fullCalls); len(extra) > 0 {
							t.Fatalf("budget %d added call rows not in full set: %v (full=%v)", limit, extra, fullCalls)
						}
					}
				}
			})
		}
	}
}

// A3: A partial inventory resolves no call between different files.
func TestPartialInventoryResolvesNoCrossFileCalls(t *testing.T) {
	for _, fx := range originRouteFixtures() {
		if fx.route == "param_narrowing" {
			continue // single-file narrowing fixtures have no cross-file calls
		}
		t.Run(fx.route+"/"+fx.lang, func(t *testing.T) {
			snap := loadCallsSnapshot(t, partialView{workspace: fx.files, partial: true}, nil)
			defPath := map[string]string{}
			for _, row := range snap.Tables["definitions"] {
				id, _ := row[0].(string)
				p, _ := row[4].(string)
				defPath[id] = p
			}
			for _, row := range snap.Tables["calls"] {
				callerPath, _ := row[2].(string)
				calleeID, _ := row[8].(string)
				if calleePath := defPath[calleeID]; calleePath != "" && calleePath != callerPath {
					t.Fatalf("partial inventory resolved cross-file call %v -> %v (%s -> %s)", row[0], row[1], callerPath, calleePath)
				}
			}
			foundLeftOut := false
			for _, row := range snap.Tables["unresolved_calls"] {
				if row[6] == "origin_left_out" {
					foundLeftOut = true
				}
			}
			if !foundLeftOut {
				t.Fatalf("partial inventory did not mark cross-file call origin_left_out: unresolved=%v", snap.Tables["unresolved_calls"])
			}
		})
	}
}

// A12: Uncertainty reaches only what the rule names.
func TestUncertaintyReachesOnlyScopedSets(t *testing.T) {
	for _, fx := range originRouteFixtures() {
		if len(fx.unrelated) == 0 {
			continue
		}
		t.Run(fx.route+"/"+fx.lang, func(t *testing.T) {
			combined := maps.Clone(fx.files)
			maps.Copy(combined, fx.unrelated)

			fullSnap := loadCallsSnapshot(t, combined, nil)
			fullCalls := callKeys(fullSnap)
			unrelatedSnap := loadCallsSnapshot(t, fx.unrelated, nil)
			unrelatedCalls := callKeys(unrelatedSnap)
			if len(unrelatedCalls) == 0 {
				t.Fatalf("unrelated fixture produced no calls rows")
			}

			ov := oversizedCopy(combined, fx.declaringFile)
			ovSnap := loadCallsSnapshot(t, ov, nil)
			ovCalls := callKeys(ovSnap)

			if fx.scoped {
				for k := range unrelatedCalls {
					if !ovCalls[k] {
						t.Fatalf("scoped language %s lost unrelated call %s when %s was oversized (full=%v got=%v)", fx.lang, k, fx.declaringFile, fullCalls, ovCalls)
					}
				}
			} else {
				defPath := map[string]string{}
				for _, row := range ovSnap.Tables["definitions"] {
					id, _ := row[0].(string)
					p, _ := row[4].(string)
					defPath[id] = p
				}
				for _, row := range ovSnap.Tables["calls"] {
					callerPath, _ := row[2].(string)
					calleeID, _ := row[8].(string)
					if calleePath := defPath[calleeID]; calleePath != "" && calleePath != callerPath {
						t.Fatalf("language-wide %s resolved cross-file call %v -> %v despite left-out %s", fx.lang, row[0], row[1], fx.declaringFile)
					}
				}
			}
		})
	}
}

// A13: Java and Kotlin header read scopes uncertainty only on a clean,
// terminated top-level package clause inside 64 KiB.
func TestJavaKotlinHeaderReadScoping(t *testing.T) {
	type langSpec struct {
		lang      string
		ext       string
		declPath  string
		caller    string
		callerTxt string
		unrelDecl string
		unrelTxt  string
		unrelCall string
		unrelCTxt string
		clean     []string
		unknown   []string
	}
	commentPad := func(n int) string {
		if n <= 4 {
			return ""
		}
		return "/*" + strings.Repeat("a", n-4) + "*/"
	}
	tailPad := strings.Repeat("\n", graph.MaxFileBytes)

	specs := []langSpec{
		{
			lang:      "java",
			ext:       ".java",
			declPath:  "pkg/B.java",
			caller:    "A.java",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			unrelDecl: "other/U.java",
			unrelTxt:  "package other;\npublic class U { public static int u() { return 2; } }\n",
			unrelCall: "V.java",
			unrelCTxt: "import static other.U.u;\nclass V { int v() { return u(); } }\n",
			clean: []string{
				"package pkg;\npublic class B { public static int f() { return 1; } }\n" + tailPad,
				commentPad(1024) + "\npackage pkg;\n" + tailPad,
				commentPad(graph.MaxHeaderBytes-32) + "\npackage pkg;\n" + tailPad,
			},
			unknown: []string{
				// No package clause.
				"public class B { public static int f() { return 1; } }\n" + tailPad,
				// Clause past 64 KiB.
				commentPad(graph.MaxHeaderBytes) + "\npackage pkg;\n" + tailPad,
				// Clause reaches end of 64 KiB without terminator (prefix of longer name).
				commentPad(graph.MaxHeaderBytes-len("package pkg")) + "package pkg.more;\n" + tailPad,
				// Clause inside recovery error.
				"class Broken { package pkg; }\n" + tailPad,
				// Window ends inside a multibyte character before terminator.
				strings.Repeat(" ", graph.MaxHeaderBytes-len("package pkg")-1) + "package pkg" + "\u00e9;\n" + tailPad,
			},
		},
		{
			lang:      "kotlin",
			ext:       ".kt",
			declPath:  "pkg/B.kt",
			caller:    "A.kt",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			unrelDecl: "other/U.kt",
			unrelTxt:  "package other\nfun u() = 2\n",
			unrelCall: "V.kt",
			unrelCTxt: "import other.u as w\nfun v() = w()\n",
			clean: []string{
				"package pkg\nfun f() = 1\n" + tailPad,
				"package pkg; fun f() = 1\n" + tailPad,
				commentPad(1024) + "\npackage pkg\n" + tailPad,
				commentPad(graph.MaxHeaderBytes-32) + "\npackage pkg\n" + tailPad,
			},
			unknown: []string{
				// No package clause.
				"fun f() = 1\n" + tailPad,
				// Clause past 64 KiB.
				commentPad(graph.MaxHeaderBytes) + "\npackage pkg\n" + tailPad,
				// Clause reaches end of 64 KiB without terminator (prefix of longer name).
				commentPad(graph.MaxHeaderBytes-len("package pkg")) + "package pkg.more\n" + tailPad,
				// Clause inside recovery error.
				"class Broken { package pkg }\n" + tailPad,
				// Window ends inside a multibyte character before terminator.
				strings.Repeat(" ", graph.MaxHeaderBytes-len("package pkg")-1) + "package pkg" + "\u00e9\n" + tailPad,
			},
		},
	}

	for _, sp := range specs {
		t.Run(sp.lang, func(t *testing.T) {
			for i, body := range sp.clean {
				t.Run(fmt.Sprintf("clean_%d", i), func(t *testing.T) {
					w := workspace{
						sp.declPath:  body,
						sp.caller:    sp.callerTxt,
						sp.unrelDecl: sp.unrelTxt,
						sp.unrelCall: sp.unrelCTxt,
					}
					snap := loadCallsSnapshot(t, w, nil)
					calls := callKeys(snap)
					if len(calls) != 1 {
						t.Fatalf("clean header %d should keep unrelated call only, got %d calls: %v", i, len(calls), calls)
					}
					diags := leftOutDiagnostics(snap)
					if len(diags) != 1 || diags[0].Set != "pkg" || diags[0].Count != 1 {
						t.Fatalf("clean header %d diagnostics = %+v, want set=pkg count=1", i, diags)
					}
				})
			}
			for i, body := range sp.unknown {
				t.Run(fmt.Sprintf("unknown_%d", i), func(t *testing.T) {
					w := workspace{
						sp.declPath:  body,
						sp.caller:    sp.callerTxt,
						sp.unrelDecl: sp.unrelTxt,
						sp.unrelCall: sp.unrelCTxt,
					}
					snap := loadCallsSnapshot(t, w, nil)
					calls := callKeys(snap)
					if len(calls) != 0 {
						t.Fatalf("unknown header %d must make every %s package uncertain, got calls: %v", i, sp.lang, calls)
					}
					diags := leftOutDiagnostics(snap)
					if len(diags) != 1 || diags[0].Set != "*" || diags[0].Count != 1 {
						t.Fatalf("unknown header %d diagnostics = %+v, want set=* count=1", i, diags)
					}
				})
			}
		})
	}
}

// A15: origin_left_out names the set, cause, up to 20 visible paths in order,
// and full count (including hidden paths); duplicate module names give the
// language's ambiguous_* reason and no origin_left_out row.
func TestOriginLeftOutDiagnosticsAndAmbiguityControl(t *testing.T) {
	for _, fx := range originRouteFixtures() {
		if fx.expectedSet == "" {
			continue
		}
		t.Run(fx.route+"/"+fx.lang, func(t *testing.T) {
			ov := oversizedCopy(fx.files, fx.declaringFile)
			snap := loadCallsSnapshot(t, ov, nil)
			foundUnresolved := false
			for _, row := range snap.Tables["unresolved_calls"] {
				if row[6] == "origin_left_out" {
					foundUnresolved = true
				}
			}
			if !foundUnresolved {
				t.Fatalf("expected origin_left_out unresolved site, got %v", snap.Tables["unresolved_calls"])
			}
			diags := leftOutDiagnostics(snap)
			if len(diags) != 1 {
				t.Fatalf("expected 1 origin_left_out diagnostic row, got %+v", diags)
			}
			d := diags[0]
			if d.Lang != fx.lang || d.Set != fx.expectedSet || d.Count != 1 || !slices.Equal(d.Paths, []string{fx.declaringFile}) || !slices.Equal(d.Causes, []string{"oversized"}) {
				t.Fatalf("unexpected diagnostic detail: %+v (want lang=%s set=%s path=%s cause=oversized)", d, fx.lang, fx.expectedSet, fx.declaringFile)
			}
			// Control: two files claiming the same module name give ambiguous_* and no origin_left_out.
			if len(fx.duplicate) > 0 && fx.ambiguousReason != "" {
				dup := maps.Clone(fx.files)
				maps.Copy(dup, fx.duplicate)
				dupSnap := loadCallsSnapshot(t, dup, nil)
				if got := leftOutDiagnostics(dupSnap); len(got) != 0 {
					t.Fatalf("duplicate module must not emit origin_left_out: %+v", got)
				}
				foundAmb := false
				for _, row := range dupSnap.Tables["unresolved_calls"] {
					if row[6] == fx.ambiguousReason {
						foundAmb = true
					}
				}
				if !foundAmb {
					t.Fatalf("duplicate module expected %s, got %v", fx.ambiguousReason, dupSnap.Tables["unresolved_calls"])
				}
			}
		})
	}

	t.Run("cap_20_and_hidden_paths", func(t *testing.T) {
		w := workspace{
			"app.py": "from lib import f\ndef g():\n    return f()\n",
			"lib.py": "def f():\n    return 1\n",
		}
		hidden := map[string]bool{}
		pad := strings.Repeat(" ", graph.MaxFileBytes+1)
		for i := range 25 {
			p := fmt.Sprintf("z_%02d.py", i)
			w[p] = "# oversized\n" + pad
			if i == 0 || i == 24 {
				hidden[p] = true
			}
		}
		snap := loadCallsSnapshot(t, visibilityView{workspace: w, hidden: hidden}, nil)
		diags := leftOutDiagnostics(snap)
		if len(diags) != 1 {
			t.Fatalf("expected 1 origin_left_out diagnostic, got %+v", diags)
		}
		d := diags[0]
		if d.Lang != "python" || d.Set != "*" || d.Count != 25 || len(d.Paths) != 20 {
			t.Fatalf("cap/visibility mismatch: %+v", d)
		}
		if !slices.IsSorted(d.Paths) {
			t.Fatalf("paths not sorted: %v", d.Paths)
		}
		for _, p := range d.Paths {
			if hidden[p] {
				t.Fatalf("hidden path %s leaked in diagnostic paths", p)
			}
		}
		for _, row := range snap.Tables["diagnostics"] {
			if row[0] == "origin_left_out" {
				detail, _ := row[8].(string)
				for hp := range hidden {
					if strings.Contains(detail, hp) {
						t.Fatalf("hidden path %s leaked in detail %s", hp, detail)
					}
				}
			}
		}
	})
}
