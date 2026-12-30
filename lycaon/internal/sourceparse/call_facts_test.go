package sourceparse

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// sources is the text each node of a loaded file covers, by node id.
func sources(t *testing.T, files workspace, snap relation.Snapshot) map[string]string {
	t.Helper()
	cols := schemaCols(t, "nodes")
	text := map[string]string{}
	for _, row := range snap.Tables["nodes"] {
		text[reqString(t, row, cols, "id")] = files[reqString(t, row, cols, "path")][reqInt64(t, row, cols, "start_byte"):reqInt64(t, row, cols, "end_byte")]
	}
	return text
}

func TestArgumentsReachTheirParametersAndCallsTheirReturns(t *testing.T) {
	t.Parallel()
	files := workspace{"src/lib.rs": "fn f(left: i32, right: i32) -> i32 { left }\nfn g(a: i32, b: i32) -> i32 { f(a, b) }\nfn h(c: i32) -> i32 { f(c) }\nfn k(d: i32) -> i32 { let e = g(d, d); e }\n"}
	snap := loadTables(t, files, "nodes", "calls", "parameters", "arguments", "returns", "edges", "diagnostics")
	text := sources(t, files, snap)

	cols := schemaCols(t, "arguments")
	var pairs []string
	for _, row := range snap.Tables["arguments"] {
		pairs = append(pairs, text[reqString(t, row, cols, "value_id")]+">"+text[optString(t, row, cols, "parameter_id")])
	}
	slices.Sort(pairs)
	if want := []string{"a>left: i32", "b>right: i32", "c>", "d>a: i32", "d>b: i32"}; !slices.Equal(pairs, want) {
		t.Errorf("arguments reach %q, want %q", pairs, want)
	}

	cols = schemaCols(t, "returns")
	implicit := map[string]bool{}
	for _, row := range snap.Tables["returns"] {
		implicit[text[reqString(t, row, cols, "value_id")]] = reqInt64(t, row, cols, "implicit") == 1
	}
	if !implicit["f(a, b)"] {
		t.Errorf("the last expression of g is no implicit return: %v", implicit)
	}

	cols = schemaCols(t, "edges")
	var argument []string
	result := map[string]string{}
	for _, row := range snap.Tables["edges"] {
		from, to := text[reqString(t, row, cols, "source_id")], text[reqString(t, row, cols, "target_id")]
		switch reqString(t, row, cols, "kind") {
		case relation.EdgeArgument:
			argument = append(argument, from+">"+to)
		case relation.EdgeResult:
			result[from] = to
		}
	}
	if result["f(a, b)"] != "g(d, d)" {
		t.Errorf("the implicit return of g reaches %q, want its caller", result["f(a, b)"])
	}
	slices.Sort(argument)
	if want := []string{"a>left: i32", "b>right: i32", "d>a: i32", "d>b: i32"}; !slices.Equal(argument, want) {
		t.Errorf("argument edges %q, want %q", argument, want)
	}

	cols = schemaCols(t, "diagnostics")
	gaps := map[string]bool{}
	for _, row := range snap.Tables["diagnostics"] {
		if reqString(t, row, cols, "reason") == "argument_mapping" {
			gaps[text[optString(t, row, cols, "entity_id")]] = true
		}
	}
	if !gaps["f(c)"] || gaps["f(a, b)"] {
		t.Errorf("argument_mapping gaps at %v, want f(c) only", gaps)
	}
}

// A name an import leaves out, or one the file declares itself, does not lead
// to the imported module.
func TestImportsThatLeaveANameOutBindNothing(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		files  workspace
		target string
	}{
		"dart hide":        {workspace{"b.dart": "int f() => 1;\n", "m.dart": "import 'b.dart' hide f;\nint g() => f();\n"}, ""},
		"clojure exclude":  {workspace{"b.clj": "(ns b)\n(defn f [] 1)\n", "m.clj": "(ns m (:require [b :refer :all :exclude [f]]))\n(defn g [] (f))\n"}, ""},
		"elixir except":    {workspace{"b.ex": "defmodule B do\n  def f(), do: 1\nend\n", "m.ex": "defmodule M do\n  import B, except: [f: 0]\n  def g(), do: f()\nend\n"}, ""},
		"python local":     {workspace{"b.py": "def f():\n    return 1\n", "m.py": "from b import f\ndef g():\n    def f():\n        return 2\n    return f()\n"}, "m.py"},
		"javascript local": {workspace{"b.js": "export function f() { return 1 }\n", "m.js": "import { f } from './b.js';\nfunction g() { function f() { return 2 } return f() }\n"}, "m.js"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			snap := loadTables(t, c.files, "nodes", "calls")
			cols := schemaCols(t, "nodes")
			at := map[string]string{}
			for _, row := range snap.Tables["nodes"] {
				at[reqString(t, row, cols, "id")] = reqString(t, row, cols, "path")
			}
			cols = schemaCols(t, "calls")
			for _, row := range snap.Tables["calls"] {
				if got := at[reqString(t, row, cols, "callee_id")]; got != c.target {
					t.Errorf("the call leads to %q, want %q", got, c.target)
				}
			}
		})
	}
}

// Each call is one site, also when its callee is computed or another call.
func TestEveryCallIsOneSite(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		files workspace
		sites []string
	}{
		"perl reference":        {workspace{"a.pl": "sub g { my ($f) = @_; return $f->(1); }\n"}, []string{"$f->(1)"}},
		"python chained":        {workspace{"a.py": "def g(f):\n    return f(1)(2)(3)\n"}, []string{"f(1)", "f(1)(2)", "f(1)(2)(3)"}},
		"javascript optional":   {workspace{"a.js": "function g(o) { return o?.m(o.n?.()) }\n"}, []string{"o.n?.()", "o?.m(o.n?.())"}},
		"ruby safe navigation":  {workspace{"a.rb": "def g(o)\n  o&.m(o.n())\nend\n"}, []string{"o&.m(o.n())", "o.n()"}},
		"go function value":     {workspace{"a.go": "package a\nfunc g(m map[string]func() int) int { return m[\"k\"]() }\n"}, []string{"m[\"k\"]()"}},
		"rust through a field":  {workspace{"src/lib.rs": "struct S { f: fn() -> i32 }\nfn g(s: S) -> i32 { (s.f)() }\n"}, []string{"(s.f)()"}},
		"kotlin function value": {workspace{"a.kt": "fun g(f: () -> (() -> Int)) = f()()\n"}, []string{"f()", "f()()"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			snap := loadTables(t, c.files, "nodes", "calls", "unresolved_calls")
			text := sources(t, c.files, snap)
			var got []string
			for _, table := range []string{"calls", "unresolved_calls"} {
				cols := schemaCols(t, table)
				for _, row := range snap.Tables[table] {
					got = append(got, text[reqString(t, row, cols, "site_id")])
				}
			}
			slices.Sort(got)
			slices.Sort(c.sites)
			if !slices.Equal(got, c.sites) {
				t.Errorf("sites %q, want %q", got, c.sites)
			}
		})
	}
}
