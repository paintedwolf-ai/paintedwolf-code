package grammar

// Computed holds, per grammar whose callee can be the value of another
// call, a call of a call result. The call site is the node spanning the last
// len(Site) bytes of the first occurrence of At. The callee comes from a
// call of the declared f, which resolves.
var Computed = map[string]struct{ Path, Text, At, Site string }{
	"c":          {"a.c", "typedef int (*F)(void);\nF f(void){return 0;}\nint g(void){return f()();}\n", "f()()", "f()()"},
	"c_sharp":    {"A.cs", "class A { static System.Func<int> f()=>null; int g()=>f()(); }", "f()()", "f()()"},
	"cpp":        {"a.cpp", "auto f(){ return []{ return 1; }; }\nint g(){ return f()(); }\n", "f()()", "f()()"},
	"dart":       {"a.dart", "Function f() => () => 1;\nint g() => f()();\n", "f()()", "()"},
	"elixir":     {"a.ex", "defmodule A do\n  def f, do: fn -> 1 end\n  def g, do: f().()\nend\n", "f().()", "f().()"},
	"go":         {"a.go", "package a\nfunc f() func() int { return nil }\nfunc g() int { return f()() }\n", "f()()", "f()()"},
	"hack":       {"a.hack", "<?hh\nfunction f(): (function(): int) { return () ==> 1; }\nfunction g(): int { return f()(); }\n", "f()()", "f()()"},
	"javascript": {"a.js", "function f(){ return () => 1 }\nfunction g(){ return f()() }\n", "f()()", "f()()"},
	"jsonnet":    {"a.jsonnet", "local f() = function() 1; f()()", "f()()", "f()()"},
	"julia":      {"a.jl", "f() = () -> 1\ng() = f()()\n", "f()()", "f()()"},
	"kotlin":     {"A.kt", "fun f(): () -> Int = { 1 }\nfun g() = f()()\n", "f()()", "f()()"},
	"lua":        {"a.lua", "local function f() return function() return 1 end end\nlocal function g() return f()() end\n", "f()()", "f()()"},
	"ocaml":      {"a.ml", "let f () = fun () -> 1\nlet g () = (f ()) ()\n", "(f ()) ()", "(f ()) ()"},
	"php":        {"a.php", "<?php function f(){ return fn() => 1; } function g(){ return f()(); }", "f()()", "f()()"},
	"python":     {"a.py", "def f():\n    return lambda: 1\ndef g():\n    return f()()\n", "f()()", "f()()"},
	"r":          {"a.r", "f <- function() function() 1\ng <- function() f()()\n", "f()()", "f()()"},
	"rust":       {"a.rs", "fn f() -> fn() -> i32 { || 1 }\nfn g() -> i32 { f()() }\n", "f()()", "f()()"},
	"scala":      {"A.scala", "object A { def f(): () => Int = () => 1\n def g() = f()() }\n", "f()()", "f()()"},
	"swift":      {"a.swift", "func f() -> () -> Int { { 1 } }\nfunc g() -> Int { f()() }\n", "f()()", "f()()"},
	"typescript": {"a.ts", "function f(): () => number { return () => 1 }\nfunction g(): number { return f()() }\n", "f()()", "f()()"},
	"vue":        {"a.vue", "<template><b>x</b></template><script setup>function f(){ return () => 1 }\nfunction g(){ return f()() }</script>", "f()()", "f()()"},
	"bash":       {"a.sh", "f() { echo g; }\ng() { $(f); }\n", "$(f)", "$(f)"},
}

// NoComputed names callable grammars without a recorded call site whose
// callee is computed, and why.
var NoComputed = map[string]string{
	"apex":       "methods are not values",
	"cairo":      "a call result is not invoked by call syntax",
	"circom":     "templates and functions are not values",
	"clojure":    "a list whose head is not a symbol is not recorded as a call site",
	"commonlisp": "a computed function is called through funcall",
	"groovy":     "a call result is not invoked by call syntax",
	"java":       "methods are not values",
	"move":       "functions are not values",
	"perl":       "a call through a code reference with ->() is not recorded as a call site",
	"powershell": "a computed command is invoked through the call operator on a value",
	"promql":     "functions are not values",
	"ql":         "predicates are not values",
	"scheme":     "a list whose head is not a symbol is not recorded as a call site",
	"ruby":       "a computed callee is invoked through call on a receiver",
	"solidity":   "a call result is not invoked by call syntax",
}

// Punctuated holds, per grammar whose names may contain punctuation, a
// function so named and a call of it. Name is the declared name.
var Punctuated = map[string]struct{ Path, Text, Name string }{
	"clojure":    {"a.clj", "(defn ok? [] true)\n(defn g [] (ok?))\n", "ok?"},
	"commonlisp": {"a.lisp", "(defun *ok* () t)\n(defun g () (*ok*))\n", "*ok*"},
	"elixir":     {"a.ex", "defmodule A do\n  def ok?, do: true\n  def g, do: ok?()\nend\n", "ok?"},
	"ruby":       {"a.rb", "def save!\n  1\nend\ndef g\n  save!\nend\n", "save!"},
	"scheme":     {"a.scm", "(define (ok?) #t)\n(define (g) (ok?))\n", "ok?"},
}
