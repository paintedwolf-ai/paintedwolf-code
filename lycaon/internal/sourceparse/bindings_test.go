package sourceparse

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
)

// Use source spans on both sides of each binding. An identically named decoy
// in another scope (or even on the same line) must never satisfy the join.
type bindingCase struct {
	lang      string
	files     workspace
	use, site string
	def, decl string
	returned  int
	status    int
}

func (b bindingCase) check(t *testing.T) {
	t.Helper()
	start := strings.LastIndex(b.files[b.use], b.site)
	dest := strings.Index(b.files[b.def], b.decl)
	if start < 0 || dest < 0 {
		t.Fatalf("invalid source markers for %s", b.lang)
	}
	want := fmt.Sprintf("%s|%d|%d|%s|%d|%d\n", b.use, start, start+len(b.site), b.def, dest, b.returned)
	c := managed(t, b.files)
	const query = `SELECT s.path,s.start_byte,s.end_byte,d.path,d.start_byte,c.returned
 FROM calls c JOIN nodes s ON s.id=c.site_id JOIN nodes d ON d.id=c.callee_id
 ORDER BY s.path,s.start_byte;`
	for range 2 {
		got := c.query(t, query, b.status)
		if got != want {
			t.Fatalf("resolved %q, want %q", got, want)
		}
		trees := 0
		for name := range b.files {
			if filekind.LanguageForPath(name) != "" {
				trees++
			}
		}
		if b.lang == "vue" {
			trees += 3
		} // script setup and both event expressions
		if int(c.parses.Load()) != trees {
			t.Fatalf("reread syntax for %s: %d", b.lang, c.parses.Load())
		}
	}
}

var compiled = []bindingCase{
	{"c", workspace{"a.c": "static int f(){return 1;} int g(){return f();}", "b.c": "static int f(){return 2;}"}, "a.c", "f()", "a.c", "static int f", 1, 0},
	{"cpp", workspace{"a.cpp": "namespace A{int f(int x){return x;} int f(double x){return 0;}} int g(){return A::f(1);} template<class T> int h(T x){return A::f(x);}"}, "a.cpp", "A::f(1)", "a.cpp", "int f(int", 1, 3},
	{"go", workspace{"a.go": "package a\nimport b \"example/b\"\nfunc g() int {return b.F()}\nfunc h(b T)int{return b.F ()}\n", "b/lib.go": "package b\nfunc F()int{return 1}\n", "go.mod": goManifest}, "a.go", "b.F()", "b/lib.go", "func F", 1, 3},
	{"rust", workspace{"a.rs": "mod a { pub fn f()->i32 {1} } use a::f as h; fn g()->i32{h()}"}, "a.rs", "h()", "a.rs", "pub fn f", 1, 0},
	{"move", workspace{"a.move": "module 0x1::A { public fun f(): u64 { 1 } fun g(): u64 { 0x1::A::f() } }", "b.move": "module 0x2::A { public fun f(): u64 { 2 } }"}, "a.move", "0x1::A::f()", "a.move", "public fun f", 1, 3},
	{"solidity", workspace{"a.sol": "library A { function f() internal pure returns(uint){return 1;} } contract B { function g() public pure returns(uint){return A.f();} function h() public pure returns(uint){return f();} }"}, "a.sol", "A.f()", "a.sol", "function f", 1, 3},
}

func TestCompiledBindings(t *testing.T) {
	for _, tc := range compiled {
		t.Run(tc.lang, tc.check)
	}
}

func TestInputWiring(t *testing.T) {
	const source = "template T(){ signal input a; } template G(){ signal input a; component t = T(); t.a <== 1; }"
	c := managed(t, workspace{"a.circom": source})
	const q = `SELECT s.start_byte,d.start_byte FROM refs r JOIN nodes s ON s.id=r.id JOIN nodes d ON d.id=r.target_id ORDER BY s.start_byte;`
	want := fmt.Sprintf("%d|0\n%d|%d\n", strings.LastIndex(source, "T()"), strings.Index(source, "a <=="), strings.Index(source, "a;"))
	if got := c.query(t, q, 3); got != want {
		t.Fatalf("unexpected component or input binding %q", got)
	}
}

var typed = []bindingCase{
	{"apex", workspace{"A.cls": "class A { static Integer f(){return 1;} static Integer g(){return A.f();} }", "B.cls": "class B { static Integer f(){return 2;} }"}, "A.cls", "A.f()", "A.cls", "static Integer f", 1, 3},
	{"c_sharp", workspace{"A.cs": "using X = A; class A {public static int F()=>1; int G()=>X.F(); int H(dynamic v)=>v.F();}"}, "A.cs", "X.F()", "A.cs", "public static int F", 1, 3},
	{"dart", workspace{"a.dart": "import 'b.dart' as b; import 'c.dart' as c; int g()=>b.f();", "b.dart": "int f()=>1;", "c.dart": "int f()=>2;"}, "a.dart", "()", "b.dart", "int f", 1, 3},
	{"groovy", workspace{"A.groovy": "class A { static int f(){return 1} }\nA.f()\ndelegate.f()\n"}, "A.groovy", "A.f()", "A.groovy", "static int f", 0, 3},
	{"java", workspace{"A.java": "import static pkg.B.f; class A {int g(){return f();}}", "pkg/B.java": "package pkg; public class B { public static int f(){return 1;} }", "pkg/D.java": "package pkg; public class D { public static int f(){return 2;} }", "C.java": "import static pkg.B.*; import static pkg.D.*; class C {int h(){return f();}}"}, "A.java", "f()", "pkg/B.java", "public static int f", 1, 3},
	{"kotlin", workspace{"A.kt": "import pkg.f as h\nfun g() = h()\n", "B.kt": "package pkg\nfun f() = 1\n"}, "A.kt", "h()", "B.kt", "fun f()", 1, 3},
	{"scala", workspace{"A.scala": "import pkg.B.{f => h}\nobject A { def g() = h() }", "B.scala": "package pkg\nobject B { def f() = 1 }"}, "A.scala", "h()", "B.scala", "def f", 1, 3},
	{"swift", workspace{"a.swift": "func f(label x: Int) -> Int { x }\nfunc f(other x: Int) -> Int { x }\nfunc g() -> Int { f(label: 1) }"}, "a.swift", "f(label: 1)", "a.swift", "func f(label", 1, 3},
	{"ql", workspace{"a.ql": "predicate f(int x) { x = 1 } predicate f(int x, int y) { x = y } predicate g() { f(1) }"}, "a.ql", "f(1)", "a.ql", "predicate f(int x)", 0, 3},
}

func TestStaticAndTypedBindings(t *testing.T) {
	for _, tc := range typed {
		t.Run(tc.lang, tc.check)
	}
}

var forms = []bindingCase{
	{"bash", workspace{"a.sh": "f() { echo ok; }\n\"${cmd}\"\nf\n"}, "a.sh", "f", "a.sh", "f() {", 0, 3},
	{"clojure", workspace{"a.clj": "(ns a (:require [b :as bb])) (defn g [] '(bb/f) (bb/f))", "b.clj": "(ns b) (defn f [] 1)"}, "a.clj", "(bb/f)", "b.clj", "(defn f", 1, 3},
	{"commonlisp", workspace{"a.lisp": "(labels ((f () 1)) '(f) (f))"}, "a.lisp", "(f)", "a.lisp", "(f ()", 0, 3},
	{"elixir", workspace{"a.ex": "defmodule A do\n alias App.B, as: C\n def g(x), do: x |> C.f()\nend\n", "b.ex": "defmodule App.B do\n def f(x), do: x\nend\n"}, "a.ex", "C.f()", "b.ex", "def f(x)", 0, 3},
	{"hack", workspace{"a.hack": "<?hh\nnamespace A; class B {public static function f(): int {return 1;}} function g(): int { return B::f(); }"}, "a.hack", "B::f()", "a.hack", "public static", 1, 3},
	{"jsonnet", workspace{"a.jsonnet": "local f(x) = x; { a: f(1) }"}, "a.jsonnet", "f(1)", "a.jsonnet", "f(x)", 0, 3},
	{"julia", workspace{"a.jl": "module A\nf() = 1\nend\ng() = A.f()\n"}, "a.jl", "A.f()", "a.jl", "f() = 1", 1, 3},
	{"lua", workspace{"a.lua": "local function f() return 1 end\nlocal function g() return f() end\nlocal function shadow(f) return f(2) end"}, "a.lua", "f()", "a.lua", "local function f", 1, 3},
	{"ocaml", workspace{"a.ml": "module A = struct let f x = x end\nmodule B = A\nlet g x = B.f x"}, "a.ml", "B.f x", "a.ml", "let f x = x", 1, 3},
	{"perl", workspace{"a.pl": "package A; sub f { return 1; } sub g { return A::f(); }"}, "a.pl", "A::f()", "a.pl", "sub f", 1, 3},
	{"php", workspace{"a.php": "<?php namespace A; use function B\\f as h; function g(){return h();}", "b.php": "<?php namespace B; function f(){return 1;}"}, "a.php", "h()", "b.php", "function f", 1, 3},
	{"powershell", workspace{"a.ps1": "function Foo { 1 }\n& $cmd\nFoo\n"}, "a.ps1", "Foo", "a.ps1", "function Foo", 0, 3},
	{"r", workspace{"a.r": "f <- function() 1\nx <- quote(f())\ng <- function() f()"}, "a.r", "f()", "a.r", "f <-", 1, 3},
	{"ruby", workspace{"a.rb": "module A\n def self.f; 1; end\nend\nA.f()\n"}, "a.rb", "A.f()", "a.rb", "def self.f", 0, 3},
	{"scheme", workspace{"a.scm": "(letrec ((f (lambda () 1))) '(f) (f))"}, "a.scm", "(f)", "a.scm", "(f (lambda", 1, 3},
	{"tsx", workspace{"a.tsx": "import {f as h} from './b'; export function g(){return <p>{h()}</p>}", "b.ts": "export function f(){return 1}"}, "a.tsx", "h()", "b.ts", "function f", 0, 0},
	{"typescript", workspace{"a.ts": "import {f as h} from './b'; export function g():number{return h()}", "b.ts": "export function f(){return 1}", "c.ts": "import type {f as h} from './b'; function run(){return h()}"}, "a.ts", "h()", "b.ts", "function f", 1, 3},
}

func TestDynamicAndFunctionalBindings(t *testing.T) {
	for _, tc := range forms {
		t.Run(tc.lang, tc.check)
	}
}

// JSX evaluation calls inside the returned element are not themselves
// direct returns. Preserve UTF-8 offsets through the SQL site and enclosing-symbol join.
func TestJSXBindingResolution(t *testing.T) {
	for _, path := range []string{"app.jsx", "app.js"} {
		for _, prefix := range []string{"π", "λ\n中文"} {
			code := "function f(){return 1} function View(){return <div>" + prefix + "{f()}</div>}"
			t.Run(path+"/"+prefix, bindingCase{"javascript", workspace{path: code}, path, "f()", path, "function f", 0, 0}.check)
		}
	}
}

func TestVueOriginalRegions(t *testing.T) {
	const source = `<template><div><button @click="f(2)">go</button><section v-for="f in handlers"><button @click="f(1)">other</button></section></div></template>
<script setup>
function f(){}
</script>`
	bindingCase{"vue", workspace{"a.vue": source}, "a.vue", "f(2)", "a.vue", "function f()", 0, 3}.check(t)
}

func TestValueReexportAndLexicalShadowing(t *testing.T) {
	bindingCase{"javascript", workspace{
		"app.js":    "import {alias as h} from './barrel'; function g(){return h()} function shadow(h){return h(1)}",
		"barrel.js": "export {f as alias} from './lib';",
		"lib.js":    "export function f(){return 1}",
	}, "app.js", "h()", "lib.js", "function f", 1, 3}.check(t)
}

func TestBashArithmeticAndNestedSubshells(t *testing.T) {
	for _, step := range []struct {
		source, sites string
		status        int
	}{
		{"(( 1 ))\n", "", 3},
		{"( ( 1 ) )\n", "1\n", 3},
	} {
		c := managed(t, workspace{"math.sh": step.source})
		if got := c.query(t, "SELECT spelling FROM unresolved_calls;", step.status); got != step.sites {
			t.Fatalf("%q produced %q", step.source, got)
		}
	}
}

func TestBoundedCandidatesCannotHideOverflow(t *testing.T) {
	const query = `SELECT u.reason,u.bounded,count(k.candidate_id) FROM unresolved_calls u LEFT JOIN call_candidates k USING(site_id) GROUP BY u.site_id;`
	const definition = "predicate f(int x) { x = 1 }\n"
	for _, tc := range []struct {
		count    int
		expected string
	}{
		{0, "unresolved_target|0|0\n"},
		{2, "ambiguous_target|1|2\n"},
		{64, "ambiguous_target|1|64\n"},
		{65, "candidate_overflow|0|64\n"},
	} {
		source := strings.Repeat(definition, tc.count) + "predicate run() { f(1) }"
		c := managed(t, workspace{"dispatch.ql": source})
		status := 3
		if tc.count == 0 {
			status = 0
		}
		if got := c.query(t, query, status); got != tc.expected {
			t.Fatalf("dispatch with %d candidates: %q", tc.count, got)
		}
		if got := c.query(t, "SELECT count(*) FROM calls;", 3); got != "0\n" {
			t.Fatalf("invented target: %s", got)
		}
	}
}

func TestPackageFunctionsAndResultSlotsAcrossFiles(t *testing.T) {
	w := workspace{
		"interp/values.go":      "package interp\nfunc num(n int) int { return n }\ntype value int\nfunc (v value) num() int {return 0}\n",
		"interp/calls.go":       "package interp\nfunc run(n int)(int,int){\n if n>0{return num(1),n}\n return n,num(2)\n}\nfunc shadow(num func(int)int)int{return num(1)}\nfunc method(v value)int{return v.num()}\n",
		"interp/values_test.go": "package interp_test\nfunc num(x int)int{return x}\n",
		"other/values.go":       "package interp\nfunc num(x int)int{return x}\n",
	}
	c := managed(t, w)
	const query = `SELECT n.path,c.line,r.position,c.returned
 FROM calls c JOIN returns r ON c.site_id=r.value_id
 JOIN nodes n ON n.id=c.callee_id
 ORDER BY c.line;`
	for range 2 {
		if got := c.query(t, query, 3); got != "interp/values.go|3|0|0\ninterp/values.go|4|1|0\n" {
			t.Fatalf("incorrect return slots %q", got)
		}
	}
	w["interp/conflict.go"] = "package interp\nfunc num(n int) int {return n+1}\n"
	if got := c.query(t, query, 3); got != "" {
		t.Fatalf("selected arbitrary competing definition %q", got)
	}
	// A missing return edge must not conceal a wrongly resolved site.
	if got := c.query(t, "SELECT count(*) FROM calls WHERE path='interp/calls.go' AND line IN (3,4)", 3); got != "0\n" {
		t.Fatalf("resolved ambiguous Go calls %q", got)
	}
}

func TestInitializerEnclosingSymbolIsNamedWithoutChangingPackageResolution(t *testing.T) {
	w := workspace{
		"source.go":     "package api\nfunc Updated() int {return 1}\nfunc Caller() int {return Updated()}\n",
		"init.go":       "package api\nvar Result = Updated()\n",
		"sub/source.go": "package api\nfunc Updated() int {return 2}\nvar Result = Updated()\n",
	}
	c := managed(t, w)
	const joins = `SELECT c.caller,c.callee,d.name,d.kind,d.path
 FROM calls c JOIN definitions d ON d.id=c.caller_id
 WHERE c.caller=d.qualified_name ORDER BY d.path;`
	const want = "init.go|Updated|init.go|module|init.go\nCaller|Updated|Caller|function|source.go\nsub|sub.Updated|sub|module|sub/source.go\n"
	for range 2 {
		if got := c.query(t, joins, 0); got != want {
			t.Fatalf("initializer or callee identity changed: %q", got)
		}
		if got := c.query(t, "SELECT name,qualified_name FROM definitions WHERE path='source.go' AND kind='module';", 0); got != "source.go|source.go\n" {
			t.Fatalf("unnamed warm enclosing symbol: %q", got)
		}
	}
	if c.parses.Load() != 3 {
		t.Fatalf("initializer query reparsed %d sources", c.parses.Load())
	}
}

// A real provider must be able to exclude the unrelated declared target,
// not just an invented name or an ID from another generation.
func TestQualifiedCallCoverage(t *testing.T) {
	const definition = "predicate f() { 1 = 1 }\n"
	const rest = "predicate other() { 1 = 2 }\npredicate run() { f() }"
	const query = "SELECT count(*) FROM calls WHERE callee="
	w := workspace{}
	c := managed(t, w)
	for _, tc := range []struct {
		defs               int
		sites              string
		related, unrelated int
		hits               string
	}{
		{1, "", 0, 0, "1\n"},
		{2, "1|2\n", 3, 0, "0\n"},
		{0, "0|0\n", 3, 3, "0\n"},
		{1, "", 0, 0, "1\n"},
	} {
		w["dispatch.ql"] = strings.Repeat(definition, tc.defs) + rest
		if got := c.query(t, "SELECT qualified_name FROM definitions WHERE name='other'", 0); got != "dispatch.other\n" {
			t.Fatalf("missing unrelated declaration %q", got)
		}
		const inventory = "SELECT u.bounded,count(k.candidate_id) FROM unresolved_calls u LEFT JOIN call_candidates k USING(site_id) GROUP BY u.site_id"
		if got := c.query(t, inventory, 0); got != tc.sites {
			t.Fatalf("unresolved inventory %q want %q", got, tc.sites)
		}
		if got := c.query(t, query+"'dispatch.f'", tc.related); got != tc.hits {
			t.Fatalf("resolved uncertain call %q want %q", got, tc.hits)
		}
		if got := c.query(t, query+"'dispatch.other'", tc.unrelated); got != "0\n" {
			t.Fatalf("spurious call %q", got)
		}
		t.Logf("declarations=%d inventory=%q target_status=%d unrelated_status=%d", tc.defs, tc.sites, tc.related, tc.unrelated)
	}
}
