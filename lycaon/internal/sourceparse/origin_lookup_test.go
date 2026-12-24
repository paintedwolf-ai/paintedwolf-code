package sourceparse

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

type routeFixture struct {
	route           string
	lang            string
	scoped          bool
	ambiguousReason string
	expectedSet     string
	declaringFile   string
	callerFile      string
	malformedDecl   string // malformed replacement for declaringFile (parse_recovery A15)
	files           workspace
	aliasFiles      workspace // alias variation
	memberFiles     workspace // member call through import variation
	nonExportFiles  workspace // non-exported declaration (must not resolve)
	competing       workspace // competing declaration or Python module-write variation
	unrelated       workspace // unrelated declaring + calling pair in another module/package/dir (A12)
	unrelatedCaller string
	duplicate       workspace // second file claiming the same module name (A15 control)
}

var goManifest = grammar.Manifests["go"].Text

var originRouteFixtures = []routeFixture{
	{
		route:           "module_import",
		lang:            "python",
		scoped:          false,
		ambiguousReason: "ambiguous_import",
		expectedSet:     "*",
		declaringFile:   "lib.py",
		callerFile:      "app.py",
		malformedDecl:   "def f(:\n",
		files: workspace{
			"lib.py": "def f():\n    return 1\n",
			"app.py": "from lib import f\ndef g():\n    return f()\n",
		},
		aliasFiles: workspace{
			"lib.py": "def f():\n    return 1\n",
			"app.py": "from lib import f as h\ndef g():\n    return h()\n",
		},
		memberFiles: workspace{
			"lib.py": "def f():\n    return 1\n",
			"app.py": "import lib\ndef g():\n    return lib.f()\n",
		},
		nonExportFiles: workspace{
			"lib.py": "def f():\n    return 1\nf = other\n",
			"app.py": "from lib import f\ndef g():\n    return f()\n",
		},
		competing: workspace{
			"lib/__init__.py": "def f(x):\n    return x\n",
		},
		unrelated: workspace{
			"other_lib.py": "def u():\n    return 2\n",
			"other_app.py": "from other_lib import u\ndef v():\n    return u()\n",
		},
		unrelatedCaller: "other_app.py",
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
		callerFile:      "m.js",
		malformedDecl:   "export function f( {\n",
		files: workspace{
			"b.js": "export function f() { return 1 }\n",
			"m.js": "import { f } from './b.js';\nexport function g() { return f() }\n",
		},
		aliasFiles: workspace{
			"b.js": "export function f() { return 1 }\n",
			"m.js": "import { f as h } from './b.js';\nexport function g() { return h() }\n",
		},
		memberFiles: workspace{
			"b.js": "export function f() { return 1 }\n",
			"m.js": "import * as b from './b.js';\nexport function g() { return b.f() }\n",
		},
		nonExportFiles: workspace{
			"b.js": "function f() { return 1 }\n",
			"m.js": "import { f } from './b.js';\nexport function g() { return f() }\n",
		},
		unrelated: workspace{
			"u.js": "export function u() { return 2 }\n",
			"v.js": "import { u } from './u.js';\nexport function v() { return u() }\n",
		},
		unrelatedCaller: "v.js",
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
		callerFile:      "m.ts",
		malformedDecl:   "export function f(: number {\n",
		files: workspace{
			"b.ts": "export function f(): number { return 1 }\n",
			"m.ts": "import { f } from './b.js';\nexport function g(): number { return f() }\n",
		},
		aliasFiles: workspace{
			"b.ts": "export function f(): number { return 1 }\n",
			"m.ts": "import { f as h } from './b.js';\nexport function g(): number { return h() }\n",
		},
		memberFiles: workspace{
			"b.ts": "export function f(): number { return 1 }\n",
			"m.ts": "import * as b from './b.js';\nexport function g(): number { return b.f() }\n",
		},
		nonExportFiles: workspace{
			"b.ts": "function f(): number { return 1 }\n",
			"m.ts": "import { f } from './b.js';\nexport function g(): number { return f() }\n",
		},
		unrelated: workspace{
			"u.ts": "export function u(): number { return 2 }\n",
			"v.ts": "import { u } from './u.js';\nexport function v(): number { return u() }\n",
		},
		unrelatedCaller: "v.ts",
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
		callerFile:      "m.js",
		malformedDecl:   "export function f( {\n",
		files: workspace{
			"b.js":  "export function f() { return 1 }\n",
			"re.js": "export { f } from './b.js';\n",
			"m.js":  "import { f as h } from './re.js';\nexport function g() { return h() }\n",
		},
		unrelated: workspace{
			"u.js": "export function u() { return 2 }\n",
			"v.js": "import { u } from './u.js';\nexport function v() { return u() }\n",
		},
		unrelatedCaller: "v.js",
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
		callerFile:      "m.ts",
		malformedDecl:   "export function f(: number {\n",
		files: workspace{
			"b.ts":  "export function f(): number { return 1 }\n",
			"re.ts": "export { f } from './b.js';\n",
			"m.ts":  "import { f as h } from './re.js';\nexport function g(): number { return h() }\n",
		},
		unrelated: workspace{
			"u.ts": "export function u(): number { return 2 }\n",
			"v.ts": "import { u } from './u.js';\nexport function v(): number { return u() }\n",
		},
		unrelatedCaller: "v.ts",
		duplicate: workspace{
			"b.js": "export function f() { return 2 }\n",
		},
	},
	{
		route:           "module_import",
		lang:            "go",
		scoped:          true,
		ambiguousReason: "ambiguous_target",
		expectedSet:     "b",
		declaringFile:   "b/lib.go",
		callerFile:      "m.go",
		malformedDecl:   "package b\nfunc F( {\n",
		files: workspace{
			"go.mod":   goManifest,
			"b/lib.go": "package b\nfunc F() int { return 1 }\n",
			"m.go":     "package m\nimport \"example/b\"\nfunc g() int { return b.F() }\n",
		},
		aliasFiles: workspace{
			"go.mod":   goManifest,
			"b/lib.go": "package b\nfunc F() int { return 1 }\n",
			"m.go":     "package m\nimport alias \"example/b\"\nfunc g() int { return alias.F() }\n",
		},
		nonExportFiles: workspace{
			"go.mod":   goManifest,
			"b/lib.go": "package b\nfunc f() int { return 1 }\n",
			"m.go":     "package m\nimport b \"example/b\"\nfunc g() int { return b.f() }\n",
		},
		unrelated: workspace{
			"u/lib.go": "package u\nfunc U() int { return 2 }\n",
			"v.go":     "package v\nimport u \"example/u\"\nfunc w() int { return u.U() }\n",
		},
		unrelatedCaller: "v.go",
		duplicate: workspace{
			"b/extra.go": "package b\nfunc F() int { return 2 }\n",
		},
	},
	{
		route:           "same_package",
		lang:            "go",
		scoped:          true,
		ambiguousReason: "incomplete_package",
		expectedSet:     "interp",
		declaringFile:   "interp/a.go",
		callerFile:      "interp/b.go",
		malformedDecl:   "package interp\nfunc f( {\n",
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
		unrelatedCaller: "other/b.go",
	},
	{
		route:           "module_import",
		lang:            "rust",
		scoped:          true,
		ambiguousReason: "ambiguous_import",
		expectedSet:     "b",
		declaringFile:   "b.rs",
		callerFile:      "m.rs",
		malformedDecl:   "pub fn f( -> {\n",
		files: workspace{
			"b.rs": "pub fn f() -> i32 { 1 }\n",
			"m.rs": "use b::f;\nfn g() -> i32 { f() }\n",
		},
		aliasFiles: workspace{
			"b.rs": "pub fn f() -> i32 { 1 }\n",
			"m.rs": "use b::f as h;\nfn g() -> i32 { h() }\n",
		},
		nonExportFiles: workspace{
			"b.rs": "fn f() -> i32 { 1 }\n",
			"m.rs": "use b::f;\nfn g() -> i32 { f() }\n",
		},
		unrelated: workspace{
			"u.rs": "pub fn u() -> i32 { 2 }\n",
			"v.rs": "use u::u as w;\nfn r() -> i32 { w() }\n",
		},
		unrelatedCaller: "v.rs",
	},
	{
		route:           "module_import",
		lang:            "dart",
		scoped:          true,
		ambiguousReason: "ambiguous_import",
		expectedSet:     "b",
		declaringFile:   "b.dart",
		callerFile:      "m.dart",
		malformedDecl:   "int f( => ;\n",
		files: workspace{
			"b.dart": "int f() => 1;\n",
			"m.dart": "import 'b.dart' show f;\nint g() => f();\n",
		},
		memberFiles: workspace{
			"b.dart": "int f() => 1;\n",
			"m.dart": "import 'b.dart' as b;\nint g() => b.f();\n",
		},
		unrelated: workspace{
			"u.dart": "int u() => 2;\n",
			"v.dart": "import 'u.dart' as u;\nint v() => u.u();\n",
		},
		unrelatedCaller: "v.dart",
	},
	{
		route:         "declared_package",
		lang:          "java",
		scoped:        true,
		expectedSet:   "pkg",
		declaringFile: "pkg/B.java",
		callerFile:    "A.java",
		malformedDecl: "package pkg;\npublic class B { public static int f( {\n",
		files: workspace{
			"pkg/B.java": "package pkg;\npublic class B { public static int f() { return 1; } }\n",
			"A.java":     "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
		},
		nonExportFiles: workspace{
			"pkg/B.java": "package pkg;\npublic class B { public int f() { return 1; } }\n",
			"A.java":     "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
		},
		competing: workspace{
			"pkg/B2.java": "package pkg;\npublic class B { public static int f(int x) { return x; } }\n",
		},
		unrelated: workspace{
			"other/U.java": "package other;\npublic class U { public static int u() { return 2; } }\n",
			"V.java":       "import static other.U.u;\nclass V { int v() { return u(); } }\n",
		},
		unrelatedCaller: "V.java",
	},
	{
		route:         "declared_package",
		lang:          "c_sharp",
		scoped:        false,
		expectedSet:   "*",
		declaringFile: "B.cs",
		callerFile:    "A.cs",
		malformedDecl: "class B { public static int F( => ;\n",
		files: workspace{
			"B.cs": "class B { public static int F() => 1; }\n",
			"A.cs": "using X = B;\nclass A { int G() => X.F(); }\n",
		},
		nonExportFiles: workspace{
			"B.cs": "class B { public int F() => 1; }\n",
			"A.cs": "using X = B;\nclass A { int G() => X.F(); }\n",
		},
		competing: workspace{
			"B2.cs": "class B { public static int F(int x) => x; }\n",
		},
		unrelated: workspace{
			"U.cs": "class U { public static int W() => 2; }\n",
			"V.cs": "using Y = U;\nclass V { int R() => Y.W(); }\n",
		},
		unrelatedCaller: "V.cs",
	},
	{
		route:         "declared_package",
		lang:          "kotlin",
		scoped:        true,
		expectedSet:   "pkg",
		declaringFile: "pkg/B.kt",
		callerFile:    "A.kt",
		malformedDecl: "package pkg\nfun f( = \n",
		files: workspace{
			"pkg/B.kt": "package pkg\nfun f() = 1\n",
			"A.kt":     "import pkg.f\nfun g() = f()\n",
		},
		aliasFiles: workspace{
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
		unrelatedCaller: "V.kt",
	},
	{
		route:         "declared_package",
		lang:          "scala",
		scoped:        false,
		expectedSet:   "*",
		declaringFile: "B.scala",
		callerFile:    "A.scala",
		malformedDecl: "package pkg\nobject B { def f( = \n",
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
		unrelatedCaller: "V.scala",
	},
	{
		route:         "declared_package",
		lang:          "php",
		scoped:        false,
		expectedSet:   "*",
		declaringFile: "b.php",
		callerFile:    "m.php",
		malformedDecl: "<?php namespace B; function f( {\n",
		files: workspace{
			"b.php": "<?php namespace B; function f() { return 1; }\n",
			"m.php": "<?php namespace M; use function B\\f; function g() { return f(); }\n",
		},
		aliasFiles: workspace{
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
		unrelatedCaller: "v.php",
	},
	{
		route:         "declared_package",
		lang:          "elixir",
		scoped:        false,
		expectedSet:   "*",
		declaringFile: "b.ex",
		callerFile:    "m.ex",
		malformedDecl: "defmodule B do\n  def f(\n",
		files: workspace{
			"b.ex": "defmodule B do\n  def f, do: 1\nend\n",
			"m.ex": "defmodule M do\n  alias B\n  def g, do: B.f()\nend\n",
		},
		aliasFiles: workspace{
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
		unrelatedCaller: "v.ex",
	},
	{
		route:         "declared_package",
		lang:          "clojure",
		scoped:        false,
		expectedSet:   "*",
		declaringFile: "b.clj",
		callerFile:    "m.clj",
		malformedDecl: "(ns b) (defn f [\n",
		files: workspace{
			"b.clj": "(ns b)\n(defn f [] 1)\n",
			"m.clj": "(ns m (:require [b :as b]))\n(defn g [] (b/f))\n",
		},
		aliasFiles: workspace{
			"b.clj": "(ns b)\n(defn f [] 1)\n",
			"m.clj": "(ns m (:require [b :as bb]))\n(defn g [] (bb/f))\n",
		},
		competing: workspace{
			"b2.clj": "(ns b)\n(defn f [] 2)\n",
		},
		unrelated: workspace{
			"u.clj": "(ns u)\n(defn u [] 2)\n",
			"v.clj": "(ns v (:require [u :as u]))\n(defn r [] (u/u))\n",
		},
		unrelatedCaller: "v.clj",
	},
	{
		route:         "child_module",
		lang:          "python",
		scoped:        false,
		expectedSet:   "*",
		declaringFile: "app/pkg/tools.py",
		callerFile:    "app/pkg/use.py",
		malformedDecl: "def convert(:\n",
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
		unrelatedCaller: "other/pkg/call.py",
	},
}

// schemaCols returns column name -> index derived directly from the workspace SQL schema.
func schemaCols(t *testing.T, table string) map[string]int {
	t.Helper()
	objs, err := schema.Objects()
	testutil.FailErr(t, "schema objects", err)
	for _, o := range objs {
		if o.Qualified() != table {
			continue
		}
		open := strings.IndexByte(o.SQL, '(')
		close := strings.LastIndexByte(o.SQL, ')')
		if open < 0 || close <= open {
			t.Fatalf("unexpected DDL for %s: %s", table, o.SQL)
		}
		cols := map[string]int{}
		depth := 0
		start := open + 1
		idx := 0
		flush := func(seg string) {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				return
			}
			fields := strings.Fields(seg)
			if len(fields) == 0 {
				return
			}
			switch strings.ToUpper(fields[0]) {
			case "PRIMARY", "UNIQUE", "CHECK", "FOREIGN", "CONSTRAINT":
				return
			}
			cols[fields[0]] = idx
			idx++
		}
		for i := open + 1; i < close; i++ {
			switch o.SQL[i] {
			case '(':
				depth++
			case ')':
				depth--
			case ',':
				if depth == 0 {
					flush(o.SQL[start:i])
					start = i + 1
				}
			}
		}
		flush(o.SQL[start:close])
		return cols
	}
	t.Fatalf("table %s not found in workspace schema", table)
	return nil
}

func reqString(t *testing.T, row []any, cols map[string]int, col string) string {
	t.Helper()
	idx, ok := cols[col]
	if !ok || idx >= len(row) {
		t.Fatalf("column %s missing (idx=%d len=%d)", col, idx, len(row))
	}
	s, ok := row[idx].(string)
	if !ok {
		t.Fatalf("column %s has type %T (%v), want string", col, row[idx], row[idx])
	}
	return s
}

func optString(t *testing.T, row []any, cols map[string]int, col string) string {
	t.Helper()
	idx, ok := cols[col]
	if !ok || idx >= len(row) {
		t.Fatalf("column %s missing (idx=%d len=%d)", col, idx, len(row))
	}
	if row[idx] == nil {
		return ""
	}
	s, ok := row[idx].(string)
	if !ok {
		t.Fatalf("column %s has type %T (%v), want string or nil", col, row[idx], row[idx])
	}
	return s
}

func reqInt64(t *testing.T, row []any, cols map[string]int, col string) int64 {
	t.Helper()
	idx, ok := cols[col]
	if !ok || idx >= len(row) {
		t.Fatalf("column %s missing (idx=%d len=%d)", col, idx, len(row))
	}
	v, ok := row[idx].(int64)
	if !ok {
		t.Fatalf("column %s has type %T (%v), want int64", col, row[idx], row[idx])
	}
	return v
}

func optInt64(t *testing.T, row []any, cols map[string]int, col string) (int64, bool) {
	t.Helper()
	idx, ok := cols[col]
	if !ok || idx >= len(row) {
		t.Fatalf("column %s missing (idx=%d len=%d)", col, idx, len(row))
	}
	if row[idx] == nil {
		return 0, false
	}
	v, ok := row[idx].(int64)
	if !ok {
		t.Fatalf("column %s has type %T (%v), want int64 or nil", col, row[idx], row[idx])
	}
	return v, true
}

type typedCallRow struct {
	caller, callee, path       string
	line, col                  int64
	returnedSet                bool
	returned                   int64
	siteID, callerID, calleeID string
	resultUse, lang            string
}

func callRowMultiset(t *testing.T, snap relation.Snapshot) map[typedCallRow]int {
	t.Helper()
	cols := schemaCols(t, "calls")
	out := map[typedCallRow]int{}
	for _, row := range snap.Tables["calls"] {
		ret, retSet := optInt64(t, row, cols, "returned")
		r := typedCallRow{
			caller:      reqString(t, row, cols, "caller"),
			callee:      reqString(t, row, cols, "callee"),
			path:        reqString(t, row, cols, "path"),
			line:        reqInt64(t, row, cols, "line"),
			returnedSet: retSet,
			returned:    ret,
			siteID:      reqString(t, row, cols, "site_id"),
			callerID:    reqString(t, row, cols, "caller_id"),
			calleeID:    reqString(t, row, cols, "callee_id"),
			col:         reqInt64(t, row, cols, "col"),
			resultUse:   reqString(t, row, cols, "result_use"),
			lang:        reqString(t, row, cols, "lang"),
		}
		out[r]++
	}
	return out
}

func filterCallMultisetByPath(rows map[typedCallRow]int, wantPath string) map[typedCallRow]int {
	out := map[typedCallRow]int{}
	for r, n := range rows {
		if r.path == wantPath {
			out[r] = n
		}
	}
	return out
}

func extraCallRows(sub, sup map[typedCallRow]int) []string {
	var extra []string
	for r, n := range sub {
		if n > sup[r] {
			extra = append(extra, fmt.Sprintf("%s->%s@%s:%d:%d(site=%s,callee=%s,count=%d>%d)",
				r.caller, r.callee, r.path, r.line, r.col, r.siteID, r.calleeID, n, sup[r]))
		}
	}
	slices.Sort(extra)
	return extra
}

func defPathByID(t *testing.T, snap relation.Snapshot) map[string]string {
	t.Helper()
	cols := schemaCols(t, "definitions")
	out := map[string]string{}
	for _, row := range snap.Tables["definitions"] {
		id := reqString(t, row, cols, "id")
		p := reqString(t, row, cols, "path")
		out[id] = p
	}
	return out
}

func crossFileCalls(t *testing.T, snap relation.Snapshot) []typedCallRow {
	t.Helper()
	defs := defPathByID(t, snap)
	var out []typedCallRow
	for r, n := range callRowMultiset(t, snap) {
		calleePath, ok := defs[r.calleeID]
		if !ok || calleePath == "" {
			t.Fatalf("calls row %+v references unresolved callee_id %q not in definitions", r, r.calleeID)
		}
		if calleePath != r.path {
			for range n {
				out = append(out, r)
			}
		}
	}
	return out
}

type unresolvedSite struct {
	siteID, path, reason string
}

func unresolvedSites(t *testing.T, snap relation.Snapshot) []unresolvedSite {
	t.Helper()
	cols := schemaCols(t, "unresolved_calls")
	var out []unresolvedSite
	for _, row := range snap.Tables["unresolved_calls"] {
		out = append(out, unresolvedSite{
			siteID: reqString(t, row, cols, "site_id"),
			path:   reqString(t, row, cols, "path"),
			reason: reqString(t, row, cols, "reason"),
		})
	}
	return out
}

type leftOutDetail struct {
	Lang   string   `json:"lang"`
	Set    string   `json:"set"`
	Causes []string `json:"causes"`
	Paths  []string `json:"paths"`
	Count  int      `json:"count"`
}

func leftOutDiagnostics(t *testing.T, snap relation.Snapshot) []leftOutDetail {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	var out []leftOutDetail
	for _, row := range snap.Tables["diagnostics"] {
		if reqString(t, row, cols, "reason") != "origin_left_out" {
			continue
		}
		if optString(t, row, cols, "path") != "" {
			continue
		}
		raw := reqString(t, row, cols, "detail")
		var d leftOutDetail
		testutil.FailErr(t, "unmarshal origin_left_out detail", json.Unmarshal([]byte(raw), &d))
		if lang := optString(t, row, cols, "lang"); lang != d.Lang {
			t.Fatalf("diagnostics lang=%q != detail.lang=%q", lang, d.Lang)
		}
		if entity := optString(t, row, cols, "entity_id"); entity != d.Set {
			t.Fatalf("diagnostics entity_id=%q != detail.set=%q", entity, d.Set)
		}
		out = append(out, d)
	}
	return out
}

func hasDiagnostic(t *testing.T, snap relation.Snapshot, reason, filePath string) bool {
	t.Helper()
	cols := schemaCols(t, "diagnostics")
	for _, row := range snap.Tables["diagnostics"] {
		if reqString(t, row, cols, "reason") == reason && optString(t, row, cols, "path") == filePath {
			return true
		}
	}
	return false
}

func pathCoverageComplete(t *testing.T, snap relation.Snapshot, filePath, rel string) (bool, bool) {
	t.Helper()
	cols := schemaCols(t, "coverage")
	for _, row := range snap.Tables["coverage"] {
		if reqString(t, row, cols, "path") == filePath && reqString(t, row, cols, "relation") == rel {
			return reqInt64(t, row, cols, "complete") == 1, true
		}
	}
	return false, false
}

// cappedInventoryView enforces a file cap in sorted path order and returns
// ErrInventoryPartial when the inventory exceeds the cap, matching survey listing.
type cappedInventoryView struct {
	workspace
	cap int
}

func (c cappedInventoryView) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	files, err := c.workspace.Files(ctx, reads)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(files, func(a, b graph.File) int { return strings.Compare(a.Path, b.Path) })
	if c.cap >= 0 && len(files) > c.cap {
		return files[:c.cap], graph.ErrInventoryPartial
	}
	return files, nil
}

// targetedBudgetView denies the parse projection charge only for targetPath,
// leaving all other files in the fixture analyzed so A2/A15 prove targeted budget omission.
type targetedBudgetView struct {
	workspace
	target string
	budget *targetedBudget
}

func (v targetedBudgetView) Validate(ctx context.Context) error {
	return v.workspace.Validate(ctx)
}

func (v targetedBudgetView) Read(ctx context.Context, f graph.File) ([]byte, error) {
	return v.workspace.Read(ctx, f)
}

type targetedBudget struct {
	mu           sync.Mutex
	targetBytes  int64
	deniedTarget bool
}

func (b *targetedBudget) Reserve(_ context.Context, _ string, n int64) (func(), error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.targetBytes > 0 && n == b.targetBytes {
		b.deniedTarget = true
		return nil, graph.ErrLimit
	}
	return func() {}, nil
}

// readBudgetBytes is the reservation that reading one file takes.
func readBudgetBytes(name string, size int64) int64 {
	if filekind.LanguageForPath(name) == "" {
		return 4096 + 48*size
	}
	const nodeBatch = 1024
	const nodeBytes = 160
	nodes := min(graph.MaxNodes, (int(size)/(2*nodeBatch)+1)*nodeBatch)
	return 65536 + 4*size + int64(nodes)*nodeBytes
}

// padUniqueSize ensures target has a unique byte size distinct from all other
// files in w so targetedBudget denies only target's parse projection.
func padUniqueSize(w workspace, target string) (workspace, int64) {
	out := maps.Clone(w)
	maxSize := 0
	for p, body := range out {
		if p != target && len(body) > maxSize {
			maxSize = len(body)
		}
	}
	need := maxSize + 2048 - len(out[target])
	if need > 0 {
		out[target] = out[target] + "\n" + strings.Repeat(" ", need)
	}
	return out, readBudgetBytes(target, int64(len(out[target])))
}

type visibilityView struct {
	workspace
	hidden map[string]bool
}

func (v visibilityView) PathVisible(f graph.File) bool {
	return !v.hidden[f.Path]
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

func oversizedCopy(w workspace, target string) workspace {
	out := maps.Clone(w)
	out[target] = out[target] + "\n" + strings.Repeat(" ", graph.MaxFileBytes)
	return out
}

// A2: Leaving a file out (by size or by targeted budget) never adds a calls row,
// comparing complete typed rows with identity and multiplicity across route variations.
func TestLeavingFileOutNeverAddsCallRow(t *testing.T) {
	for _, fx := range originRouteFixtures {
		type variant struct {
			name         string
			files        workspace
			expectBaseCF bool
			expectEmpty  bool
		}
		variants := []variant{
			{"base", fx.files, true, false},
		}
		if len(fx.aliasFiles) > 0 {
			variants = append(variants, variant{"alias", fx.aliasFiles, true, false})
		}
		if len(fx.memberFiles) > 0 {
			variants = append(variants, variant{"member", fx.memberFiles, true, false})
		}
		if len(fx.nonExportFiles) > 0 {
			variants = append(variants, variant{"nonexport", fx.nonExportFiles, false, true})
		}
		if len(fx.competing) > 0 {
			merged := maps.Clone(fx.files)
			maps.Copy(merged, fx.competing)
			variants = append(variants, variant{"competing", merged, false, true})
		}
		if len(fx.duplicate) > 0 {
			merged := maps.Clone(fx.files)
			maps.Copy(merged, fx.duplicate)
			variants = append(variants, variant{"duplicate", merged, false, true})
		}
		for _, v := range variants {
			t.Run(fx.route+"/"+fx.lang+"/"+v.name, func(t *testing.T) {
				fullSnap := loadCallsSnapshot(t, v.files, nil)
				fullRows := callRowMultiset(t, fullSnap)
				if v.expectBaseCF && len(crossFileCalls(t, fullSnap)) == 0 {
					t.Fatalf("variant %s produced no baseline cross-file calls rows", v.name)
				}
				if v.expectEmpty && len(fullRows) != 0 {
					t.Fatalf("variant %s expected 0 full calls rows, got %d: %v", v.name, len(fullRows), fullRows)
				}
				paths := slices.Sorted(maps.Keys(v.files))
				for _, target := range paths {
					// 1. Left out by size (oversized).
					ov := oversizedCopy(v.files, target)
					ovSnap := loadCallsSnapshot(t, ov, nil)
					if !hasDiagnostic(t, ovSnap, "oversized", target) {
						t.Fatalf("oversized %s did not record oversized diagnostic", target)
					}
					if extra := extraCallRows(callRowMultiset(t, ovSnap), fullRows); len(extra) > 0 {
						t.Fatalf("oversized %s added call rows not in full set: %v", target, extra)
					}
					// 2. Left out by targeted budget (resource_limit on target only).
					padded, denyBytes := padUniqueSize(v.files, target)
					fullPadded := callRowMultiset(t, loadCallsSnapshot(t, padded, nil))
					tb := &targetedBudget{targetBytes: denyBytes}
					bSnap := loadCallsSnapshot(t, targetedBudgetView{workspace: padded, target: target, budget: tb}, tb)
					if !tb.deniedTarget || !hasDiagnostic(t, bSnap, "resource_limit", target) {
						t.Fatalf("targeted budget did not omit %s with resource_limit", target)
					}
					if complete, ok := pathCoverageComplete(t, bSnap, target, "calls"); !ok || complete {
						t.Fatalf("targeted budget left %s coverage complete=%v ok=%v", target, complete, ok)
					}
					if extra := extraCallRows(callRowMultiset(t, bSnap), fullPadded); len(extra) > 0 {
						t.Fatalf("budget-omitted %s added call rows not in full set: %v", target, extra)
					}
				}
			})
		}
	}

}

// Verify live documents (0 padding files) and existing Python module summaries
// (32 padding files) produce identical typed calls, non-padding definitions,
// unresolved counts, and SQL query output/status across variations including module writes.
func TestPythonDocumentVsSummaryParity(t *testing.T) {
	loadCallsDefs := func(t *testing.T, v graph.View) relation.Snapshot {
		t.Helper()
		cache := graph.NewCacheWithBudget(nil)
		t.Cleanup(func() { testutil.FailErr(t, "close cache", cache.Close()) })
		src := graph.NewSourceWithBudget(cache, v, New(), nil)
		t.Cleanup(func() { testutil.FailErr(t, "close source", src.Close()) })
		snap, err := src.Load(t.Context(), []string{"calls", "definitions"})
		testutil.FailErr(t, "load calls+definitions snapshot", err)
		return snap
	}
	type defKey struct {
		id, name, kind, path string
		line, col            int64
	}
	nonPadDefs := func(t *testing.T, snap relation.Snapshot) map[defKey]int {
		t.Helper()
		cols := schemaCols(t, "definitions")
		out := map[defKey]int{}
		for _, row := range snap.Tables["definitions"] {
			p := reqString(t, row, cols, "path")
			if strings.HasPrefix(p, "pad_") {
				continue
			}
			k := defKey{
				id:   reqString(t, row, cols, "id"),
				name: reqString(t, row, cols, "name"),
				kind: reqString(t, row, cols, "kind"),
				path: p,
				line: reqInt64(t, row, cols, "line"),
				col:  reqInt64(t, row, cols, "col"),
			}
			out[k]++
		}
		return out
	}
	unresolvedCountsByPath := func(t *testing.T, snap relation.Snapshot) map[string]int {
		t.Helper()
		cols := schemaCols(t, "diagnostics")
		out := map[string]int{}
		for _, row := range snap.Tables["diagnostics"] {
			if reqString(t, row, cols, "stage") != "resolution" || optString(t, row, cols, "relation") != "calls" {
				continue
			}
			p := optString(t, row, cols, "path")
			if p == "" || strings.HasPrefix(p, "pad_") {
				continue
			}
			out[p]++
		}
		return out
	}
	for _, fx := range originRouteFixtures {
		if fx.lang != "python" {
			continue
		}
		type pyVariant struct {
			name       string
			files      workspace
			wantStatus int
		}
		pvs := []pyVariant{{"base", fx.files, 0}}
		if len(fx.aliasFiles) > 0 {
			pvs = append(pvs, pyVariant{"alias", fx.aliasFiles, 0})
		}
		if len(fx.memberFiles) > 0 {
			pvs = append(pvs, pyVariant{"member", fx.memberFiles, 0})
		}
		if len(fx.nonExportFiles) > 0 {
			pvs = append(pvs, pyVariant{"nonexport", fx.nonExportFiles, 3})
		}
		if len(fx.competing) > 0 {
			merged := maps.Clone(fx.files)
			maps.Copy(merged, fx.competing)
			pvs = append(pvs, pyVariant{"competing", merged, 3})
		}
		for _, pv := range pvs {
			t.Run(fx.route+"/"+pv.name, func(t *testing.T) {
				padded := maps.Clone(pv.files)
				for i := range 32 {
					padded[fmt.Sprintf("pad_%02d.py", i)] = "# padding\n"
				}
				docSnap := loadCallsDefs(t, pv.files)
				sumSnap := loadCallsDefs(t, padded)
				docCalls := callRowMultiset(t, docSnap)
				sumCalls := callRowMultiset(t, sumSnap)
				if !maps.Equal(docCalls, sumCalls) {
					t.Fatalf("python %s/%s document vs summary calls mismatch:\ndoc: %v\nsum: %v", fx.route, pv.name, docCalls, sumCalls)
				}
				docDefs := nonPadDefs(t, docSnap)
				sumDefs := nonPadDefs(t, sumSnap)
				if !maps.Equal(docDefs, sumDefs) {
					t.Fatalf("python %s/%s document vs summary definitions mismatch:\ndoc: %v\nsum: %v", fx.route, pv.name, docDefs, sumDefs)
				}
				docUnres := unresolvedCountsByPath(t, docSnap)
				sumUnres := unresolvedCountsByPath(t, sumSnap)
				if !maps.Equal(docUnres, sumUnres) {
					t.Fatalf("python %s/%s document vs summary unresolved counts mismatch:\ndoc: %v\nsum: %v", fx.route, pv.name, docUnres, sumUnres)
				}
				sqlQ := "SELECT caller,callee,path,line,col,site_id,caller_id,callee_id FROM calls ORDER BY 1,2,3,4,5,6,7,8;"
				docSQL := managed(t, pv.files).query(t, sqlQ, pv.wantStatus)
				sumSQL := managed(t, padded).query(t, sqlQ, pv.wantStatus)
				if docSQL != sumSQL {
					t.Fatalf("python %s/%s SQL calls output mismatch:\ndoc:\n%s\nsum:\n%s", fx.route, pv.name, docSQL, sumSQL)
				}
			})
		}
	}
}

// Parameter-shape narrowing (QL, Swift, C++) selects the exact matching
// declaration regardless of declaration order and rejects competing same-shape
// declarations. C++ narrows overloads imported from another file the same way;
// QL and Swift bind no cross-file import.
func TestParameterShapeNarrowingAndCrossFileStatus(t *testing.T) {
	defLineFor := func(t *testing.T, snap relation.Snapshot, id string) int64 {
		t.Helper()
		cols := schemaCols(t, "definitions")
		for _, row := range snap.Tables["definitions"] {
			if reqString(t, row, cols, "id") == id {
				return reqInt64(t, row, cols, "line")
			}
		}
		t.Fatalf("callee_id %q not found in definitions", id)
		return 0
	}
	cases := []struct {
		lang        string
		firstOrder  workspace
		firstLine   int64
		secondOrder workspace
		secondLine  int64
		ambiguous   workspace
		crossFile   workspace
		crossLine   int64 // 0 when the import binds nothing
	}{
		{
			lang:        "ql",
			firstOrder:  workspace{"a.ql": "predicate f(int x) { x = 1 }\npredicate f(int x, int y) { x = y }\npredicate g() { f(1) }\n"},
			firstLine:   1,
			secondOrder: workspace{"a.ql": "predicate f(int x, int y) { x = y }\npredicate f(int x) { x = 1 }\npredicate g() { f(1) }\n"},
			secondLine:  2,
			ambiguous:   workspace{"a.ql": "predicate f(int x) { x = 1 }\npredicate f(int y) { y = 2 }\npredicate g() { f(1) }\n"},
			crossFile:   workspace{"b.qll": "predicate f(int x) { x = 1 }\n", "m.ql": "import b as c\npredicate g() { c::f(1) }\n"},
		},
		{
			lang:        "swift",
			firstOrder:  workspace{"a.swift": "func f(label x: Int) -> Int { x }\nfunc f(other x: Int) -> Int { x }\nfunc g() -> Int { f(label: 1) }\n"},
			firstLine:   1,
			secondOrder: workspace{"a.swift": "func f(other x: Int) -> Int { x }\nfunc f(label x: Int) -> Int { x }\nfunc g() -> Int { f(label: 1) }\n"},
			secondLine:  2,
			ambiguous:   workspace{"a.swift": "func f(label x: Int) -> Int { x }\nfunc f(label y: Int) -> Int { y }\nfunc g() -> Int { f(label: 1) }\n"},
			crossFile:   workspace{"Package.swift": "import PackageDescription\n", "Sources/B/b.swift": "public func f(label x: Int) -> Int { x }\n", "m.swift": "import B\nfunc g() -> Int { B.f(label: 1) }\n"},
		},
		{
			lang:        "cpp",
			firstOrder:  workspace{"a.cpp": "namespace A {\nint f(int x) { return x; }\nint f(double x) { return 0; }\n}\nint g() { return A::f(1); }\n"},
			firstLine:   2,
			secondOrder: workspace{"a.cpp": "namespace A {\nint f(double x) { return 0; }\nint f(int x) { return x; }\n}\nint g() { return A::f(1); }\n"},
			secondLine:  3,
			ambiguous:   workspace{"a.cpp": "namespace A {\nint f(int x) { return x; }\nint f(int y) { return y; }\n}\nint g() { return A::f(1); }\n"},
			crossFile:   workspace{"b.cpp": "namespace B {\nint f(double x) { return 0; }\nint f(int x) { return x; }\n}\n", "m.cpp": "using B::f;\nint g() { return f(1); }\n"},
			crossLine:   3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			for _, ord := range []struct {
				name     string
				w        workspace
				wantLine int64
			}{
				{"match_first", tc.firstOrder, tc.firstLine},
				{"match_second", tc.secondOrder, tc.secondLine},
			} {
				snap := loadCallsSnapshot(t, ord.w, nil)
				rows := callRowMultiset(t, snap)
				if len(rows) != 1 {
					t.Fatalf("%s/%s narrowing expected 1 resolved call, got %d: %v", tc.lang, ord.name, len(rows), rows)
				}
				for r := range rows {
					if gotLine := defLineFor(t, snap, r.calleeID); gotLine != ord.wantLine {
						t.Fatalf("%s/%s selected wrong overload: callee_id=%s at line %d, want line %d", tc.lang, ord.name, r.calleeID, gotLine, ord.wantLine)
					}
				}
			}
			amb := callRowMultiset(t, loadCallsSnapshot(t, tc.ambiguous, nil))
			if len(amb) != 0 {
				t.Fatalf("%s competing same-shape overloads must not resolve, got %v", tc.lang, amb)
			}
			for _, files := range []workspace{tc.crossFile, padWorkspaceTo(tc.crossFile, 40)} {
				snap := loadCallsSnapshot(t, files, nil)
				var lines []int64
				for _, r := range crossFileCalls(t, snap) {
					lines = append(lines, defLineFor(t, snap, r.calleeID))
				}
				if want := []int64{tc.crossLine}; tc.crossLine == 0 && len(lines) != 0 || tc.crossLine != 0 && !slices.Equal(lines, want) {
					t.Fatalf("%s cross-file callee lines over %d files = %v, want %v", tc.lang, len(files), lines, want)
				}
			}
		})
	}
}

// A3: A partial inventory (enforced via file cap stopping below inventory size)
// resolves no call between different files.
func TestPartialInventoryResolvesNoCrossFileCalls(t *testing.T) {
	for _, fx := range originRouteFixtures {
		t.Run(fx.route+"/"+fx.lang, func(t *testing.T) {
			// Prove baseline cross-file edge exists when inventory is complete.
			fullSnap := loadCallsSnapshot(t, fx.files, nil)
			if cf := crossFileCalls(t, fullSnap); len(cf) == 0 {
				t.Fatalf("baseline fixture has no cross-file calls")
			}

			// Add a trailing file after fixture paths and cap at len(fx.files)
			// so all fixture files are listed while the file cap triggers ErrInventoryPartial.
			withExtra := maps.Clone(fx.files)
			withExtra["zzz_over_cap.txt"] = "extra\n"
			snap := loadCallsSnapshot(t, cappedInventoryView{workspace: withExtra, cap: len(fx.files)}, nil)
			if cf := crossFileCalls(t, snap); len(cf) != 0 {
				t.Fatalf("partial inventory resolved cross-file calls: %+v", cf)
			}
			foundLeftOut := false
			for _, u := range unresolvedSites(t, snap) {
				if u.path == fx.callerFile && u.reason == "origin_left_out" {
					foundLeftOut = true
				}
			}
			if !foundLeftOut {
				t.Fatalf("partial inventory did not mark %s call origin_left_out: %+v", fx.callerFile, unresolvedSites(t, snap))
			}
		})
	}
}

// A12: Uncertainty reaches only what the rule names. Scoped languages keep exact
// unrelated typed call rows unchanged; language-wide languages resolve zero cross-file calls.
func TestUncertaintyReachesOnlyScopedSets(t *testing.T) {
	for _, fx := range originRouteFixtures {
		if len(fx.unrelated) == 0 {
			continue
		}
		t.Run(fx.route+"/"+fx.lang, func(t *testing.T) {
			combined := maps.Clone(fx.files)
			maps.Copy(combined, fx.unrelated)

			fullSnap := loadCallsSnapshot(t, combined, nil)
			fullCross := crossFileCalls(t, fullSnap)
			if len(fullCross) < 2 {
				t.Fatalf("combined fixture expected >=2 baseline cross-file calls (primary+unrelated), got %d", len(fullCross))
			}
			fullUnrelRows := filterCallMultisetByPath(callRowMultiset(t, fullSnap), fx.unrelatedCaller)
			if len(fullUnrelRows) == 0 {
				t.Fatalf("combined fixture has no baseline unrelated calls at %s", fx.unrelatedCaller)
			}

			ov := oversizedCopy(combined, fx.declaringFile)
			ovSnap := loadCallsSnapshot(t, ov, nil)

			if fx.scoped {
				gotUnrelRows := filterCallMultisetByPath(callRowMultiset(t, ovSnap), fx.unrelatedCaller)
				if !maps.Equal(gotUnrelRows, fullUnrelRows) {
					t.Fatalf("scoped language %s changed unrelated rows when %s was oversized:\ngot:  %v\nwant: %v",
						fx.lang, fx.declaringFile, gotUnrelRows, fullUnrelRows)
				}
			} else {
				if cf := crossFileCalls(t, ovSnap); len(cf) != 0 {
					t.Fatalf("language-wide %s leaked cross-file calls despite left-out %s: %+v", fx.lang, fx.declaringFile, cf)
				}
			}
		})
	}
}

type headerCase struct {
	name      string
	declBody  string
	fullDecl  string // non-empty to verify full-document resolution agrees before left-out scoping
	wantSet   string
	callerTxt string
	expectLen int // 1 if unrelated call stays resolved (scoped), 0 if language-wide
}

func headerCommentPad(n int) string {
	if n <= 4 {
		return ""
	}
	return "/*" + strings.Repeat("a", n-4) + "*/"
}

func javaHeaderCases(tailPad string) []headerCase {
	return []headerCase{
		{
			name:      "clean_basic",
			declBody:  "package pkg;\npublic class B { public static int f() { return 1; } }\n" + tailPad,
			fullDecl:  "package pkg;\npublic class B { public static int f() { return 1; } }\n",
			wantSet:   "pkg",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 1,
		},
		{
			name:      "clean_leading_comment_1k",
			declBody:  headerCommentPad(1024) + "\npackage pkg;\n" + tailPad,
			wantSet:   "pkg",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 1,
		},
		{
			name:      "clean_near_64k",
			declBody:  headerCommentPad(graph.MaxHeaderBytes-32) + "\npackage pkg;\n" + tailPad,
			wantSet:   "pkg",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 1,
		},
		{
			name:      "clean_combining_mark",
			declBody:  "package pkg\u0301;\npublic class B { public static int f() { return 1; } }\n" + tailPad,
			fullDecl:  "package pkg\u0301;\npublic class B { public static int f() { return 1; } }\n",
			wantSet:   "pkg\u0301",
			callerTxt: "import static pkg\u0301.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 1,
		},
		{
			name:      "unknown_no_clause",
			declBody:  "public class B { public static int f() { return 1; } }\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 0,
		},
		{
			name:      "unknown_past_64k",
			declBody:  headerCommentPad(graph.MaxHeaderBytes) + "\npackage pkg;\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 0,
		},
		{
			name:      "unknown_truncated_without_terminator",
			declBody:  headerCommentPad(graph.MaxHeaderBytes-len("package pkg")) + "package pkg.more;\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 0,
		},
		{
			name:      "unknown_recovery_error",
			declBody:  "class Broken { package pkg; }\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 0,
		},
		{
			name:      "unknown_multibyte_cut_before_terminator",
			declBody:  strings.Repeat(" ", graph.MaxHeaderBytes-len("package pkg")-1) + "package pkg\u00e9;\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import static pkg.B.f;\nclass A { int g() { return f(); } }\n",
			expectLen: 0,
		},
	}
}

func kotlinHeaderCases(tailPad string) []headerCase {
	return []headerCase{
		{
			name:      "clean_newline",
			declBody:  "package pkg\nfun f() = 1\n" + tailPad,
			fullDecl:  "package pkg\nfun f() = 1\n",
			wantSet:   "pkg",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 1,
		},
		{
			name:      "clean_semicolon",
			declBody:  "package pkg; fun f() = 1\n" + tailPad,
			fullDecl:  "package pkg; fun f() = 1\n",
			wantSet:   "pkg",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 1,
		},
		{
			name:      "clean_near_64k",
			declBody:  headerCommentPad(graph.MaxHeaderBytes-32) + "\npackage pkg\n" + tailPad,
			wantSet:   "pkg",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 1,
		},
		{
			name:      "clean_file_annotation",
			declBody:  "@file:JvmName(\"Header\")\npackage pkg\nfun f() = 1\n" + tailPad,
			fullDecl:  "@file:JvmName(\"Header\")\npackage pkg\nfun f() = 1\n",
			wantSet:   "pkg",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 1,
		},
		{
			name:      "clean_escaped_ident",
			declBody:  "package `in`.pkg\nfun f() = 1\n" + tailPad,
			fullDecl:  "package `in`.pkg\nfun f() = 1\n",
			wantSet:   "`in`.pkg",
			callerTxt: "import `in`.pkg.f as h\nfun g() = h()\n",
			expectLen: 1,
		},
		{
			name:      "unknown_no_clause",
			declBody:  "fun f() = 1\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 0,
		},
		{
			name:      "unknown_past_64k",
			declBody:  headerCommentPad(graph.MaxHeaderBytes) + "\npackage pkg\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 0,
		},
		{
			name:      "unknown_truncated_without_terminator",
			declBody:  headerCommentPad(graph.MaxHeaderBytes-len("package pkg")) + "package pkg.more\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 0,
		},
		{
			name:      "unknown_recovery_error",
			declBody:  "class Broken { package pkg }\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 0,
		},
		{
			name:      "unknown_multibyte_cut_before_terminator",
			declBody:  strings.Repeat(" ", graph.MaxHeaderBytes-len("package pkg")-1) + "package pkg\u00e9\n" + tailPad,
			wantSet:   "*",
			callerTxt: "import pkg.f as h\nfun g() = h()\n",
			expectLen: 0,
		},
	}
}

// A13: Java and Kotlin header read shares grammar-backed package identity with
// full documents (including combining marks, Kotlin file annotations and escaped
// names) and scopes uncertainty only on a clean, terminated top-level clause inside 64 KiB.
func TestJavaKotlinHeaderReadScoping(t *testing.T) {
	tailPad := strings.Repeat("\n", graph.MaxFileBytes)

	runCases := func(t *testing.T, lang, declPath, callerPath, unrelDecl, unrelTxt, unrelCall, unrelCTxt string, cases []headerCase) {
		for _, tc := range cases {
			t.Run(lang+"/"+tc.name, func(t *testing.T) {
				// When explicit full-document fixture data is provided, verify full-document
				// resolution agrees before testing left-out scoping.
				if tc.fullDecl != "" {
					fullW := workspace{declPath: tc.fullDecl, callerPath: tc.callerTxt}
					if cf := crossFileCalls(t, loadCallsSnapshot(t, fullW, nil)); len(cf) != 1 {
						t.Fatalf("full-document resolution for %s expected 1 cross-file call, got %d", tc.name, len(cf))
					}
				}
				w := workspace{
					declPath:   tc.declBody,
					callerPath: tc.callerTxt,
					unrelDecl:  unrelTxt,
					unrelCall:  unrelCTxt,
				}
				snap := loadCallsSnapshot(t, w, nil)
				cf := crossFileCalls(t, snap)
				if len(cf) != tc.expectLen {
					t.Fatalf("%s/%s: got %d cross-file calls, want %d (%+v)", lang, tc.name, len(cf), tc.expectLen, cf)
				}
				diags := leftOutDiagnostics(t, snap)
				if len(diags) != 1 || diags[0].Set != tc.wantSet || diags[0].Count != 1 {
					t.Fatalf("%s/%s: diagnostics=%+v, want set=%q count=1", lang, tc.name, diags, tc.wantSet)
				}
			})
		}
	}

	runCases(t, "java", "pkg/B.java", "A.java",
		"other/U.java", "package other;\npublic class U { public static int u() { return 2; } }\n",
		"V.java", "import static other.U.u;\nclass V { int v() { return u(); } }\n",
		javaHeaderCases(tailPad))
	runCases(t, "kotlin", "pkg/B.kt", "A.kt",
		"other/U.kt", "package other\nfun u() = 2\n",
		"V.kt", "import other.u as w\nfun v() = w()\n",
		kotlinHeaderCases(tailPad))
}

// A15: origin_left_out names the set, cause (oversized, resource_limit, parse_recovery),
// up to 20 visible paths in order, and full count (including hidden paths);
// duplicate module names give the language's ambiguous_* reason and no origin_left_out row.
func TestOriginLeftOutDiagnosticsAndAmbiguityControl(t *testing.T) {
	for _, fx := range originRouteFixtures {
		t.Run(fx.route+"/"+fx.lang, func(t *testing.T) {
			checkCause := func(t *testing.T, label string, snap relation.Snapshot, wantCause, wantSet string) {
				t.Helper()
				foundSite := false
				for _, u := range unresolvedSites(t, snap) {
					if u.path == fx.callerFile && u.reason == "origin_left_out" {
						foundSite = true
					}
				}
				if !foundSite {
					t.Fatalf("%s: expected origin_left_out unresolved site in %s, got %+v", label, fx.callerFile, unresolvedSites(t, snap))
				}
				diags := leftOutDiagnostics(t, snap)
				if len(diags) != 1 {
					t.Fatalf("%s: expected 1 origin_left_out diagnostic row, got %+v", label, diags)
				}
				d := diags[0]
				if d.Lang != fx.lang || d.Set != wantSet || d.Count != 1 || !slices.Equal(d.Paths, []string{fx.declaringFile}) || !slices.Equal(d.Causes, []string{wantCause}) {
					t.Fatalf("%s: unexpected diagnostic detail: %+v (want lang=%s set=%s path=%s cause=%s)", label, d, fx.lang, wantSet, fx.declaringFile, wantCause)
				}
			}

			// 1. Oversized.
			checkCause(t, "oversized", loadCallsSnapshot(t, oversizedCopy(fx.files, fx.declaringFile), nil), "oversized", fx.expectedSet)

			// 2. Budget (resource_limit) on declaringFile only.
			padded, denyBytes := padUniqueSize(fx.files, fx.declaringFile)
			tb := &targetedBudget{targetBytes: denyBytes}
			checkCause(t, "resource_limit", loadCallsSnapshot(t, targetedBudgetView{workspace: padded, target: fx.declaringFile, budget: tb}, tb), "resource_limit", fx.expectedSet)

			// 3. Parse recovery (malformed declaringFile).
			if fx.malformedDecl != "" {
				mal := maps.Clone(fx.files)
				mal[fx.declaringFile] = fx.malformedDecl
				malSet := fx.expectedSet
				if fx.lang == "java" || fx.lang == "kotlin" {
					malSet = "*"
				}
				checkCause(t, "parse_recovery", loadCallsSnapshot(t, mal, nil), "parse_recovery", malSet)
			}

			// 4. Control: two files claiming the same module name give ambiguous_* and no origin_left_out.
			if len(fx.duplicate) > 0 && fx.ambiguousReason != "" {
				dup := maps.Clone(fx.files)
				maps.Copy(dup, fx.duplicate)
				dupSnap := loadCallsSnapshot(t, dup, nil)
				if got := leftOutDiagnostics(t, dupSnap); len(got) != 0 {
					t.Fatalf("duplicate module must not emit origin_left_out: %+v", got)
				}
				foundAmb := false
				for _, u := range unresolvedSites(t, dupSnap) {
					if u.path == fx.callerFile && u.reason == fx.ambiguousReason {
						foundAmb = true
					}
				}
				if !foundAmb {
					t.Fatalf("duplicate module expected %s in %s, got %+v", fx.ambiguousReason, fx.callerFile, unresolvedSites(t, dupSnap))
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
		diags := leftOutDiagnostics(t, snap)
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
		cols := schemaCols(t, "diagnostics")
		for _, row := range snap.Tables["diagnostics"] {
			if reqString(t, row, cols, "reason") == "origin_left_out" {
				detail := optString(t, row, cols, "detail")
				for hp := range hidden {
					if strings.Contains(detail, hp) {
						t.Fatalf("hidden path %s leaked in detail %s", hp, detail)
					}
				}
			}
		}
	})
}
