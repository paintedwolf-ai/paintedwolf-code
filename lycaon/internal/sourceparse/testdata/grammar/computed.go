package grammar

// Computed holds, per grammar whose callee can be a computed value, a call
// of a call result or of a function literal. The call site is the node
// spanning the last len(Site) bytes of the first occurrence of At. A call of
// the declared f, inside or producing the callee, resolves.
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
	"tsx":        {"a.tsx", "function f(): () => number { return () => 1 }\nfunction g() { return <b>{f()()}</b> }\n", "f()()", "f()()"},
	"typescript": {"a.ts", "function f(): () => number { return () => 1 }\nfunction g(): number { return f()() }\n", "f()()", "f()()"},
	"vue":        {"a.vue", "<template><b>x</b></template><script setup>function f(){ return () => 1 }\nfunction g(){ return f()() }</script>", "f()()", "f()()"},
	"bash":       {"a.sh", "f() { echo g; }\ng() { $(f); }\n", "$(f)", "$(f)"},
	"clojure":    {"a.clj", "(defn f [] (fn [] 1))\n(defn g [] ((f)))\n", "((f))", "((f))"},
	"commonlisp": {"a.lisp", "(defun f () 1)\n(defun g () ((lambda () (f))))\n", "((lambda () (f)))", "((lambda () (f)))"},
	"perl":       {"a.pl", "sub f { return sub { 1 }; }\nsub g { return &{f()}(); }\n", "&{f()}()", "&{f()}()"},
	"scheme":     {"a.scm", "(define (f) (lambda () 1))\n(define (g) (list ((f))))\n", "((f))", "((f))"},
	"cairo":      {"a.cairo", "fn f() -> felt252 { 1 }\nfn g() -> felt252 { f()() }\n", "f()()", "f()()"},
	"groovy":     {"a.groovy", "def f() { return { -> 1 } }\ndef g() { return f()() }\n", "f()()", "f()()"},
	"move":       {"a.move", "module 0x1::a {\n fun f(): |u64| u64 { |x| x }\n fun g(): u64 { f()(1) }\n}\n", "f()(1)", "f()(1)"},
	"powershell": {"a.ps1", "function f { { 1 } }\nfunction g { & (f) }\n", "& (f)", "& (f)"},
	"ruby":       {"a.rb", "def f\n  -> { 1 }\nend\ndef g\n  f().()\nend\n", "f().()", "f().()"},
	"solidity":   {"a.sol", "contract A {\n function h() internal pure returns (uint) { return 1; }\n function f() internal pure returns (function() internal pure returns (uint)) { return h; }\n function g() internal pure returns (uint) { return f()(); }\n}\n", "f()()", "f()()"},
}

// NoComputed names callable grammars whose language has no syntax for
// calling a computed value, and why.
var NoComputed = map[string]string{
	"apex":   "methods are not values; the grammar does not parse f()()",
	"circom": "templates and functions are not values; f(a)(b) instantiates an anonymous component in one call_expression",
	"java":   "methods are not values; the grammar does not parse f()()",
	"promql": "functions are not values",
	"ql":     "predicates are not values",
}

// Punctuated holds, per grammar whose names may contain punctuation, a
// function so named and a call of it. Name is the declared name.
var Punctuated = map[string]struct{ Path, Text, Name string }{
	"c_sharp":    {"a.cs", "class A {\n  static void @event() {}\n  static void g() { @event(); }\n}\n", "@event"},
	"clojure":    {"a.clj", "(defn ^:private ok? [x] x)\n(defn g [] (ok? 1))\n", "ok?"},
	"commonlisp": {"a.lisp", "(defun *ok* () t)\n(defun g () (*ok*))\n", "*ok*"},
	"elixir":     {"a.ex", "defmodule A do\n  def ok?, do: true\n  def g, do: ok?()\nend\n", "ok?"},
	"javascript": {"a.js", "function $ok() {}\nfunction g() { $ok(); }\n", "$ok"},
	"julia":      {"a.jl", "function ok!(x) x end\nfunction g() ok!(1) end\n", "ok!"},
	"kotlin":     {"a.kt", "fun `is ok`() {}\nfun g() { `is ok`() }\n", "is ok"},
	"php":        {"a.php", "<?php\nfunction ok_é() {}\nfunction g() { ok_é(); }\n", "ok_é"},
	"powershell": {"a.ps1", "function Test-Ok { 1 }\nfunction g { Test-Ok 1 }\n", "Test-Ok"},
	"r":          {"a.r", "`is ok` <- function(x) x\ng <- function() `is ok`(1)\n", "is ok"},
	"ruby":       {"a.rb", "def save!\n  1\nend\ndef g\n  save!\nend\n", "save!"},
	"rust":       {"a.rs", "fn r#try() {}\nfn g() { r#try(); }\n", "r#try"},
	"scala":      {"a.scala", "object A {\n  def `is ok`() = 1\n  def g() = `is ok`()\n}\n", "is ok"},
	"scheme":     {"a.scm", "(define (ok?) #t)\n(define (g) (ok?))\n", "ok?"},
	"swift":      {"a.swift", "func `default`() {}\nfunc g() { `default`() }\n", "default"},
	"tsx":        {"a.tsx", "function $ok() {}\nfunction g() { return <b>{$ok()}</b>; }\n", "$ok"},
	"typescript": {"a.ts", "function $ok() {}\nfunction g() { $ok(); }\n", "$ok"},
}

// SchemeSyntax holds, per R7RS form whose bindings, formals or clauses can be
// lists headed by lists, a use with such an operand. None of those lists is
// a call.
var SchemeSyntax = map[string]string{
	"define":        "(define ((curried a) b) b)",
	"let":           "(let ((y 1)) y)",
	"named let":     "(let loop ((i 1)) i)",
	"let*":          "(let* ((y 1)) y)",
	"letrec":        "(letrec ((h (lambda () 1))) (h))",
	"letrec*":       "(letrec* ((y 1)) y)",
	"let-values":    "(let-values (((a b) (values 1 2))) a)",
	"let*-values":   "(let*-values (((a b) (values 1 2))) a)",
	"let-syntax":    "(let-syntax ((m (syntax-rules () ((_ a) a)))) (m 1))",
	"letrec-syntax": "(letrec-syntax ((m (syntax-rules () ((_ a) a)))) (m 1))",
	"parameterize":  "(parameterize ((p 1)) x)",
	"guard":         "(guard (e ((string? e) 1)) 2)",
	"do":            "(do ((i 0 (+ i 1))) ((= i 3) i))",
	"cond":          "(cond ((odd? x) 1) (else 2))",
	"case":          "(case x ((1 2) 'a) (else 'b))",
	"case-lambda":   "(case-lambda ((a) a) ((a b) b))",
	"syntax-rules":  "(define-syntax m (syntax-rules () ((_ a) a)))",
}

// ComputedNested holds computed-head fixtures that nest multiple real calls
// (in both the head and its arguments) so each site can be verified to count
// exactly once.
var ComputedNested = map[string]struct {
	Path  string
	Text  string
	Calls []string
}{
	"clojure": {
		Path:  "a.clj",
		Text:  "(defn h [] 1)\n(defn f [x] (fn [y] y))\n(defn k [] 2)\n(defn g [] ((f (h)) (k)))\n",
		Calls: []string{"f", "h", "k"},
	},
	"commonlisp": {
		Path:  "a.lisp",
		Text:  "(defun h () 1)\n(defun f (x) x)\n(defun k () 2)\n(defun g () ((lambda (y) (f (h))) (k)))\n",
		Calls: []string{"f", "h", "k"},
	},
	"perl": {
		Path:  "a.pl",
		Text:  "sub h { return 1; }\nsub f { return sub { return 1; }; }\nsub k { return 2; }\nsub g { return &{f(h())}(k()); }\n",
		Calls: []string{"f", "h", "k"},
	},
	"scheme": {
		Path:  "a.scm",
		Text:  "(define (h) 1)\n(define (f x) (lambda (y) y))\n(define (k) 2)\n(define (g) ((f (h)) (k)))\n",
		Calls: []string{"f", "h", "k"},
	},
}

// QuotedComputed holds quoted computed-head data that must record neither a
// computed call site nor a call to any nested function.
var QuotedComputed = map[string]struct {
	Path  string
	Text  string
	Quote string
}{
	"clojure/quote_shorthand": {
		Path:  "a.clj",
		Text:  "(defn f [] (fn [x] x))\n(defn g [] '((f) x))\n",
		Quote: "'((f) x)",
	},
	"clojure/quote_form": {
		Path:  "a.clj",
		Text:  "(defn f [] (fn [x] x))\n(defn g [] (quote ((f) x)))\n",
		Quote: "(quote ((f) x))",
	},
	"clojure/syntax_quote": {
		Path:  "a.clj",
		Text:  "(defn f [] (fn [x] x))\n(defn g [] `((f) x))\n",
		Quote: "`((f) x)",
	},
	"commonlisp/quote_shorthand": {
		Path:  "a.lisp",
		Text:  "(defun f () 1)\n(defun g () '((lambda () (f)) x))\n",
		Quote: "'((lambda () (f)) x)",
	},
	"commonlisp/quote_form": {
		Path:  "a.lisp",
		Text:  "(defun f () 1)\n(defun g () (quote ((lambda () (f)) x)))\n",
		Quote: "(quote ((lambda () (f)) x))",
	},
	"scheme/quote_shorthand": {
		Path:  "a.scm",
		Text:  "(define (f) (lambda (x) x))\n(define (g) '((f) x))\n",
		Quote: "'((f) x)",
	},
	"scheme/quote_form": {
		Path:  "a.scm",
		Text:  "(define (f) (lambda (x) x))\n(define (g) (quote ((f) x)))\n",
		Quote: "(quote ((f) x))",
	},
	"scheme/quasiquote": {
		Path:  "a.scm",
		Text:  "(define (f) (lambda (x) x))\n(define (g) `((f) x))\n",
		Quote: "`((f) x)",
	},
	"r/quote_form": {
		Path:  "a.r",
		Text:  "f <- function() function() 1\ng <- function() quote(f()())\n",
		Quote: "quote(f()())",
	},
}

// QuotationDepth holds quasiquote/syntax-quote fixtures exercising unquote,
// unquote-splicing, nested quotation depth, and ordinary quote dominance.
var QuotationDepth = map[string]struct {
	Path            string
	Text            string
	ExpectedCalls   map[string]int
	DynamicDispatch int
}{
	"clojure/unquote_and_splice": {
		Path:            "a.clj",
		Text:            "(defn f [] (fn [x] x))\n(defn h [] [1])\n(defn g [] `[~(f) ~@(h) ((f) x)])\n",
		ExpectedCalls:   map[string]int{"f": 1, "h": 1},
		DynamicDispatch: 0,
	},
	"clojure/unquoted_computed_head": {
		Path:            "a.clj",
		Text:            "(defn f [] (fn [x] x))\n(defn g [] `[~((f) 1) ((f) 2)])\n",
		ExpectedCalls:   map[string]int{"f": 1},
		DynamicDispatch: 1,
	},
	"clojure/nested_syntax_quote": {
		Path:            "a.clj",
		Text:            "(defn f [] 1)\n(defn h [] 2)\n(defn g [] ``(~(f) ~~(h)))\n",
		ExpectedCalls:   map[string]int{"f": 0, "h": 1},
		DynamicDispatch: 0,
	},
	"scheme/unquote_and_splice": {
		Path:            "a.scm",
		Text:            "(define (f) (lambda (x) x))\n(define (h) '(1))\n(define (g) `(,(f) ,@(h) ((f) x)))\n",
		ExpectedCalls:   map[string]int{"f": 1, "h": 1},
		DynamicDispatch: 0,
	},
	"scheme/nested_quasiquote": {
		Path:            "a.scm",
		Text:            "(define (f) 1)\n(define (h) 2)\n(define (g) ``(,(f) ,,(h)))\n",
		ExpectedCalls:   map[string]int{"f": 0, "h": 1},
		DynamicDispatch: 0,
	},
	"scheme/quote_blocks_unquote": {
		Path:            "a.scm",
		Text:            "(define (f) 1)\n(define (g) '(,(f)))\n",
		ExpectedCalls:   map[string]int{"f": 0},
		DynamicDispatch: 0,
	},
	"commonlisp/unquote_and_splice": {
		Path:            "a.lisp",
		Text:            "(defun f () 1)\n(defun h () '(1))\n(defun g () `(,(f) ,@(h) ((lambda () (f)) x)))\n",
		ExpectedCalls:   map[string]int{"f": 1, "h": 1},
		DynamicDispatch: 0,
	},
	"commonlisp/nested_quasiquote": {
		Path:            "a.lisp",
		Text:            "(defun f () 1)\n(defun h () 2)\n(defun g () ``(,(f) ,,(h)))\n",
		ExpectedCalls:   map[string]int{"f": 0, "h": 1},
		DynamicDispatch: 0,
	},
}
