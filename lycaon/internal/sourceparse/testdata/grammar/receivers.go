package grammar

// Receivers holds, per grammar with receiver syntax, a call through a
// parameter receiver. Site is the invocation text and Method the member it
// names. A same-named declaration is present as a confusable.
var Receivers = map[string]struct{ Path, Text, Site, Method string }{
	"apex":       {"A.cls", "class A { static Integer m(){return 1;} Integer n(){return 2;} Integer h(A o){return o.n();} }", "o.n()", "n"},
	"c":          {"a.c", "int m(void){return 1;} struct A { int (*m)(void); }; int h(struct A o){return o.m();}", "o.m()", "m"},
	"c_sharp":    {"A.cs", "class C { public static int m()=>1; } class A { public int m()=>2; } class B { int h(A o)=>o.m(); }", "o.m()", "m"},
	"cairo":      {"a.cairo", "fn m() -> felt252 { 1 }\nfn h(o: A) -> felt252 { o.m() }\n", "o.m()", "m"},
	"clojure":    {"a.clj", "(defn m [] 1) (defn h [o] (.m o))", "(.m o)", "m"},
	"cpp":        {"a.cpp", "int m(){return 1;} struct A { int m(){return 2;} }; int h(A o){return o.m();}", "o.m()", "m"},
	"dart":       {"a.dart", "int m()=>1; class A { int m()=>2; } int h(A o)=>o.m();", "o.m()", "m"},
	"elixir":     {"a.ex", "defmodule A do\n def m(), do: 1\n def h(o), do: o.m()\nend\n", "o.m()", "m"},
	"go":         {"a.go", "package a\nfunc m() int {return 1}\ntype A struct{}\nfunc (A) m() int {return 2}\nfunc h(o A) int {return o.m()}\n", "o.m()", "m"},
	"groovy":     {"A.groovy", "def m(){1}\nclass A { def m(){2} }\ndef h(o){ o.m() }\n", "o.m()", "m"},
	"hack":       {"a.hack", "<?hh\nfunction m(): int {return 1;} class A { public function m(): int {return 2;} } function h(A $o): int { return $o->m(); }", "$o->m()", "m"},
	"java":       {"A.java", "class C { static int m(){return 1;} } class A { int m(){return 2;} } class B { int h(A o){return o.m();} }", "o.m()", "m"},
	"javascript": {"a.js", "function m(){return 1}\nclass A { m(){return 2} }\nfunction h(o){return o.m()}\n", "o.m()", "m"},
	"jsonnet":    {"a.jsonnet", "local m() = 1; local o = { m(): 2 }; o.m()", "o.m()", "m"},
	"julia":      {"a.jl", "m() = 1\nh(o) = o.m()\n", "o.m()", "m"},
	"kotlin":     {"A.kt", "fun m() = 1\nclass A { fun m() = 2 }\nfun h(o: A) = o.m()\n", "o.m()", "m"},
	"lua":        {"a.lua", "local function m() return 1 end\nlocal A = {}\nfunction A:m() return 2 end\nlocal function h(o) return o:m() end", "o:m()", "m"},
	"move":       {"a.move", "module 0x1::A { struct S has drop {} fun m(): u64 { 1 } fun h(o: S): u64 { o.m() } }", "o.m()", "m"},
	"ocaml":      {"a.ml", "let m () = 1\nlet h o = o#m ()\n", "o#m", "m"},
	"perl":       {"a.pl", "package A; sub m { return 1; } sub h { my $o = shift; return $o->m(); }", "$o->m()", "m"},
	"php":        {"a.php", "<?php function m(){return 1;} class A { function m(){return 2;} } function h($o){return $o->m();}", "$o->m()", "m"},
	"powershell": {"a.ps1", "function m { 1 }\nfunction h($o) { $o.m() }\n", "$o.m()", "m"},
	"python":     {"a.py", "def m():\n    return 1\nclass A:\n    def m(self):\n        return 2\n    def g(self):\n        return self.p.m()\ndef h(o):\n    return o.m()\n", "o.m()", "m"},
	"ql":         {"a.ql", "predicate m() { any() } class A extends int { A() { this = 1 } int m() { result = 2 } } int h(A o) { result = o.m() }", "o.m()", "m"},
	"r":          {"a.r", "m <- function() 1\nh <- function(o) o$m()", "o$m()", "m"},
	"ruby":       {"a.rb", "def m; 1; end\nclass A\n def m; 2; end\nend\ndef h(o)\n o.m()\nend\n", "o.m()", "m"},
	"rust":       {"a.rs", "fn m()->i32{1} struct A; impl A { fn m(&self)->i32{2} } fn h(o: A)->i32{o.m()}", "o.m()", "m"},
	"scala":      {"A.scala", "object M { def m() = 1 }\nclass A { def m() = 2 }\nobject B { def h(o: A) = o.m() }", "o.m()", "m"},
	"solidity":   {"a.sol", "library L { function m() internal pure returns(uint){return 1;} } contract A { function m() public pure returns(uint){return 2;} } contract B { function h(A o) public view returns(uint){return o.m();} }", "o.m()", "m"},
	"swift":      {"a.swift", "func m() -> Int { 1 }\nclass A { func m() -> Int { 2 } }\nfunc h(o: A) -> Int { o.m() }", "o.m()", "m"},
	"tsx":        {"a.tsx", "function m(){return 1}\nclass A { m(){return 2} }\nfunction h(o: A){return <b>{o.m()}</b>}\n", "o.m()", "m"},
	"typescript": {"a.ts", "function m(){return 1}\nclass A { m(){return 2} }\nfunction h(o: A){return o.m()}\n", "o.m()", "m"},
	"vue":        {"a.vue", "<template><b>x</b></template><script setup>function m(){return 1}\nfunction h(o){return o.m()}</script>", "o.m()", "m"},
}

// NoReceiver names callable grammars without member invocation syntax.
var NoReceiver = map[string]string{
	"bash":       "commands have no receiver",
	"circom":     "templates and functions have no members",
	"commonlisp": "generic functions dispatch through ordinary call syntax",
	"promql":     "functions have no receiver",
	"scheme":     "procedures have no receiver",
}
