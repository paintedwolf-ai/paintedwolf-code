package sourceparse

import (
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"gopkg.in/yaml.v3"
)

// A confusable declaration must never be selected, even on a partial
// result. Local alternatives may themselves resolve or remain uncertain.
// A syntax-error fallback is not a successful negative control.
func TestConfusableTargets(t *testing.T) {
	for _, tc := range []struct {
		label string
		files workspace
		path  string
		line  int
	}{
		{"cairo", workspace{"a.cairo": "pub fn f() -> felt252 { 1 }", "b.cairo": "use crate::a::f;\nfn g(f: felt252) -> felt252 { f() }"}, "a.cairo", 1},
		{"kotlin", workspace{"A.kt": "import pkg.f as h\nfun g(): Int {\n fun h() = 2\n return h()\n}\n", "B.kt": "package pkg\nfun f() = 1\n"}, "B.kt", 2},
		{"vue", workspace{"a.vue": `<template><Widget v-slot="{ f }"><button @click="f()">ok</button></Widget></template>
<script setup>function f(){}</script>`}, "a.vue", 2},
		{"hack", workspace{"a.hack": "<?hh\nclass B {public static function f(): int {return 1;}\npublic static function g(): int {return static::f();}}"}, "a.hack", 2},
		{"lua", workspace{"a.lua": "local function f() return 1 end\nlocal function g() local f = input; return f() end"}, "a.lua", 1},
		{"perl", workspace{"a.pl": "package A; sub f { return 1; }\nsub g { my $name = 'f'; return &$name(); }"}, "a.pl", 1},
		{"php", workspace{"a.php": "<?php namespace A; use function B\\f as h; function g($x){return $x->h();}", "b.php": "<?php namespace B; function f(){return 1;}"}, "b.php", 1},
		{"python", workspace{"a.py": "def f(): return 1\n", "b.py": "from a import f as h\ndef g(other):\n    h = other\n    return h()\n"}, "a.py", 1},
		{"ruby", workspace{"a.rb": "module A\n def self.f; 1; end\nend\nclass B\n def method_missing(name); 0; end\nend\nB.new.f()\n"}, "a.rb", 2},
		{"elixir", workspace{"a.ex": "defmodule A do\n def f(), do: 1\n def g() do\n quote do\n f()\n end\n end\nend\n"}, "a.ex", 2},
		{"ocaml", workspace{"a.ml": "module A = struct let f x = x end\nmodule B = A\nlet g x = let module B = struct let f x = 42 end in B.f x"}, "a.ml", 1},
		{"jsonnet", workspace{"a.jsonnet": "local f(x) = x;\n{ a: local f(x) = 2; f(1) }"}, "a.jsonnet", 1},
	} {
		t.Run(tc.label, func(t *testing.T) {
			c := managed(t, tc.files)
			requireWellFormed(t, tc.files)
			q := fmt.Sprintf("SELECT count(DISTINCT d.id),count(c.site_id) FROM definitions d LEFT JOIN calls c ON d.id=c.callee_id WHERE d.name='f' AND d.path='%s' AND d.line=%d", tc.path, tc.line)
			if got := c.query(t, q, 3); got != "1|0\n" {
				t.Fatalf("wrong target count or binding %q", got)
			}
		})
	}
}

// The host parser may recover malformed input into a top-level scalar
// without an explicit error node. Check the dialect independently.
func TestRecoveredYAML(t *testing.T) {
	for _, tc := range []struct{ broken, valid string }{
		{"a: [x\n", "a: [x]\n"},
		{"a: \"unterminated\n", "a: \"terminated\"\n"},
	} {
		w := workspace{}
		c := managed(t, w)
		for _, text := range []string{tc.broken, tc.valid} {
			w["doc.yaml"] = text
			status := 0
			var doc yaml.Node
			err := yaml.Unmarshal([]byte(text), &doc)
			if (err != nil) != (text == tc.broken) {
				t.Fatalf("incorrect YAML expectation for %q: %v", text, err)
			}
			if err != nil {
				status = 3
			}
			if got := c.query(t, "SELECT count(*) FROM refs", status); got != "0\n" {
				t.Fatalf("unexpected references %q", got)
			}
		}
	}
}

func requireWellFormed(t *testing.T, files workspace) {
	t.Helper()
	p := New()
	for path, code := range files {
		lang := filekind.LanguageForPath(path)
		if lang == "" {
			continue
		}
		syn, err := p.Parse(t.Context(), graph.File{Path: path, Lang: lang}, []byte(code))
		if err != nil || syn.Malformed {
			t.Fatalf("invalid source %s: %v", path, err)
		}
	}
}

// Check both alternatives by independent declaration locations. A correct
// unresolved result must keep the actual invocation and select neither
// declaration, regardless of which one happens to be indexed first.
func TestAmbiguousInvocationEvidence(t *testing.T) {
	for _, tc := range []struct {
		lang       string
		files      workspace
		defs, site string
	}{
		{"solidity", workspace{"a.sol": "contract A { function f() public virtual returns(uint){return 1;} }\ncontract B { function f() public virtual returns(uint){return 2;} }\ncontract C is A, B { function g() public returns(uint){return f();} }"}, "a.sol|1\na.sol|2\n", "a.sol|3\n"},
		{"julia", workspace{"a.jl": "module A\nf(x::Int) = 1\nf(x::String) = 2\nend\ng(x) = A.f(x)\n"}, "a.jl|2\na.jl|3\n", "a.jl|5\n"},
		{"scala", workspace{"A.scala": "object A { def f(): Int = 1 }\nobject B { def f(): Int = 2 }\nobject C { implicit def a(x: Int) = A; implicit def b(x: Int) = B; def g(i: Int) = i.f() }"}, "A.scala|1\nA.scala|2\n", "A.scala|3\n"},
		{"java", workspace{"pkg/B.java": "package pkg; public class B { public static int f(){return 1;} }", "pkg/D.java": "package pkg; public class D { public static int f(){return 2;} }", "C.java": "import static pkg.B.*;\nimport static pkg.D.*;\nclass C {int h(){return f();}}"}, "pkg/B.java|1\npkg/D.java|1\n", "C.java|3\n"},
		{"cpp", workspace{"a.cpp": "namespace A{\nint f(int x){return x;}\nint f(double x){return 0;}\n}\ntemplate<class T> int h(T x){return A::f(x);}"}, "a.cpp|2\na.cpp|3\n", "a.cpp|5\n"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			requireWellFormed(t, tc.files)
			c := managed(t, tc.files)
			for range 2 {
				const targets = "SELECT path,line FROM definitions WHERE name='f' ORDER BY path,line"
				if got := c.query(t, targets, 3); got != tc.defs {
					t.Fatalf("candidate locations %q want %q", got, tc.defs)
				}
				if got := c.query(t, "SELECT path,line,callee FROM calls", 3); got != "" {
					t.Fatalf("resolved ambiguous site %q", got)
				}
				if got := c.query(t, "SELECT path,line FROM unresolved_calls ORDER BY path,line", 3); got != tc.site {
					t.Fatalf("missing or duplicate site %q want %q", got, tc.site)
				}
			}
		})
	}
}
