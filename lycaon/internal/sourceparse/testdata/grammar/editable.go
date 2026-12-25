package grammar

// EditableFixture holds one supported-language source file with symbols `old`
// and `other` suitable for exercising rename and retarget edit capabilities.
type EditableFixture struct {
	Path, Source string
}

// Editable is the single supported-language edit fixture catalog shared across
// sourceparse and route-parity tests.
var Editable = map[string]EditableFixture{
	"circom":     {"a.circom", "function old(){ return 1; } function other(){ return 2; } function run(){ return old(); }"},
	"clojure":    {"a.clj", "(defn old [] 1) (defn other [] 2) (defn run [] (old))"},
	"commonlisp": {"a.lisp", "(labels ((old () 1) (other () 2)) (old))"},
	"elixir":     {"a.ex", "defmodule Cost do\n def old(), do: 1\n def other(), do: 2\n def run(), do: old()\nend"},
	"julia":      {"a.jl", "old() = 1\nother() = 2\nrun() = old()\n"},
	"ocaml":      {"a.ml", "let old () = 1\nlet other () = 2\nlet run () = old ()\n"},
	"ql":         {"a.ql", "predicate old() { 1 = 1 } predicate other() { 1 = 2 } predicate run() { old() }"},
	"scheme":     {"a.scm", "(letrec ((old (lambda () 1)) (other (lambda () 2))) (old))"},
	"vue":        {"a.vue", "<script setup>function old(){return 1} function other(){return 2} function run(){return old()}</script>"},
	"apex":       {"A.cls", "class A { static Integer old(){return 1;} static Integer other(){return 2;} static Integer run(){return old();} }"},
	"bash":       {"a.sh", "old(){ (( 1 )); }\nother(){ (( 2 )); }\nold\n"},
	"c_sharp":    {"A.cs", "class A { static int old()=>1; static int other()=>2; static int run()=>old(); }"},
	"cpp":        {"a.cpp", "static int old(){return 1;} static int other(){return 2;} int run(){return old();}"},
	"dart":       {"a.dart", "int old()=>1; int other()=>2; int run()=>old();"},
	"groovy":     {"A.groovy", "class A { static int old(){return 1}\nstatic int other(){return 2}\nstatic int run(){return old()} }"},
	"hack":       {"a.hack", "<?hh\nfunction old(): int {return 1;} function other(): int {return 2;} function run(): int {return old();}"},
	"java":       {"A.java", "class A { static int old(){return 1;} static int other(){return 2;} static int run(){return old();} }"},
	"jsonnet":    {"a.jsonnet", "local old() = 1, other() = 2; old()"},
	"kotlin":     {"A.kt", "fun old() = 1\nfun other() = 2\nfun run() = old()"},
	"lua":        {"a.lua", "local function old() return 1 end\nlocal function other() return 2 end\nlocal function run() return old() end"},
	"move":       {"a.move", "module 0x1::A { fun old(): u64 { 1 } fun other(): u64 { 2 } fun run(): u64 { old() } }"},
	"perl":       {"a.pl", "sub old { return 1; } sub other { return 2; } sub run { return old(); }"},
	"php":        {"a.php", "<?php function old(){return 1;} function other(){return 2;} function run(){return old();}"},
	"powershell": {"a.ps1", "function old { 1 }\nfunction other { 2 }\nold\n"},
	"r":          {"a.r", "old <- function() 1\nother <- function() 2\nrun <- function() old()"},
	"ruby":       {"a.rb", "def old; 1; end\ndef other; 2; end\ndef run; old(); end\n"},
	"scala":      {"A.scala", "object A { def old() = 1; def other() = 2; def run() = old() }"},
	"solidity":   {"a.sol", "library A { function old() internal pure returns(uint){return 1;} function other() internal pure returns(uint){return 2;} function run() internal pure returns(uint){return old();} }"},
	"swift":      {"a.swift", "func old() -> Int { 1 }\nfunc other() -> Int { 2 }\nfunc run() -> Int { old() }"},
	"c":          {"a.c", "static int old(){return 1;} static int other(){return 2;} int run(){return old();}"},
	"cairo":      {"a.cairo", "fn old() -> felt252 { 1 }\nfn other() -> felt252 { 2 }\nfn run() -> felt252 { old() }\n"},
	"go":         {"a.go", "package a\nfunc old() int{return 1}\nfunc other() int{return 2}\nfunc run() int{return old()}\n"},
	"javascript": {"a.js", "function old(){return 1} function other(){return 2} function run(){return old()}"},
	"python":     {"a.py", "def old(): return 1\ndef other(): return 2\ndef run(): return old()\n"},
	"rust":       {"a.rs", "fn old()->i32{1} fn other()->i32{2} fn run()->i32{old()}"},
	"typescript": {"a.ts", "function old():number{return 1} function other():number{return 2} function run():number{return old()}"},
	"xml":        {"a.xml", `<a xmlns:old="urn:a" xmlns:other="urn:b"><old:x/></a>`},
	"proto":      {"a.proto", `syntax="proto3"; message old {} message other {} message Run { old item = 1; }`},
	"html":       {"a.html", `<label for="old">Name</label><input id="old"><input id="other">`},
	"hcl":        {"a.tf", "locals {\n old = 1\n other = 2\n}\noutput \"value\" { value = local.old }\n"},
	"json":       {"a.json", `{"old":1,"other":2}`},
	"dockerfile": {"Dockerfile", "FROM alpine AS old\nFROM alpine AS other\nCOPY --from=old /a /b\n"},
	"yaml":       {"a.yaml", "a: &old 1\nb: *old\nc: &other 2\n"},
}
