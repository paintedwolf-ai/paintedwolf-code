package sourceparse

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// Every language has a registered complete-zero syntax witness, a real
// semantic edge, and a broken source. A parser recovery cannot certify
// absence, even when no facts are emitted for the invalid input.
func TestEditedSemanticTargets(t *testing.T) {
	for _, lang := range filekind.SupportedLanguages() {
		t.Run(lang, func(t *testing.T) {
			tc, ok := editable[lang]
			if lang == "promql" {
				tc.path = "metric.promql"
				tc.source = `rate(metric{label="metric"}[5m])`
			} else if !ok {
				t.Fatalf("missing target for %s", lang)
			}
			// Put both declarations before the use so the edit changes
			// the reference and keeps both candidate definitions in scope.
			if lang == "html" {
				tc.source = `<input id="old"><input id="other"><label for="old">Name</label>`
			}
			if lang == "yaml" {
				tc.source = "a: &old 1\nc: &other 2\nb: *old\n"
			}
			w := workspace{tc.path: tc.source}
			c := managed(t, w)
			for pass := range 2 {
				text := tc.source
				target := "old"
				if pass > 0 {
					target = "other"
					switch lang {
					case "json":
						text = `{"old":100,"other":3}`
					case "promql":
						text = `rate(other{label="metric"}[5m])`
					default:
						k := strings.LastIndex(text, "old")
						if k < 0 || k == strings.Index(text, "old") {
							t.Fatal("missing independent use")
						}
						text = text[:k] + target + text[k+3:]
					}
				}
				w[tc.path] = text
				cold := c.parses.Load()
				links := "SELECT site_id,callee_id FROM calls"
				switch lang {
				case "promql":
					const selector = "SELECT s.start_byte,s.end_byte,d.start_byte FROM edges e JOIN nodes s ON s.id=e.source_id JOIN nodes d ON d.id=e.target_id WHERE e.kind='selector_input'"
					if got, want := c.query(t, selector, 3), fmt.Sprintf("5|%d|0\n", len(text)-1); got != want {
						t.Fatalf("selector %q want %q", got, want)
					}
				case "json":
					const pointer = "SELECT n.start_byte,p.kind FROM nodes n JOIN nodes p ON p.id=n.parent_id WHERE n.name='/other' AND n.kind='number'"
					if got, want := c.query(t, pointer, 0), fmt.Sprintf("%d|pair\n", len(text)-2); got != want {
						t.Fatalf("pointer %q want %q", got, want)
					}
				default:
					switch lang {
					case "dockerfile", "hcl", "html", "proto", "xml", "yaml":
						links = "SELECT id,target_id FROM refs"
					}
					q := `WITH RECURSIVE links(site,target) AS (` + links + `),
 parents(site,id) AS (SELECT site,site FROM links UNION SELECT p.site,n.parent_id FROM parents p JOIN nodes n ON n.id=p.id WHERE n.parent_id IS NOT NULL)
 SELECT d.name,count(DISTINCT p.site),sum(n.parent_id IS NULL) FROM links l JOIN definitions d ON d.id=l.target JOIN parents p USING(site) JOIN nodes n ON n.id=p.id GROUP BY d.name ORDER BY d.name`
					if got, want := c.query(t, q, 0), target+"|1|1\n"; got != want {
						t.Fatalf("binding %q want %q", got, want)
					}
					other := "other"
					if pass > 0 {
						other = "old"
					}
					if got := c.query(t, "SELECT count(*) FROM ("+q+") WHERE name='"+other+"'", 0); got != "0\n" {
						t.Fatalf("conflicting binding %q", got)
					}
				}
				before := c.parses.Load()
				if before <= cold {
					t.Fatalf("source revision did not require a new parse")
				}
				const empty = "SELECT count(*) FROM nodes WHERE start_byte<0 OR end_byte<start_byte;"
				if got := c.query(t, empty, 0); got != "0\n" {
					t.Fatalf("invalid spans %q", got)
				}
				if c.parses.Load() != before {
					t.Fatalf("reparsed warm source %d -> %d", before, c.parses.Load())
				}
			}
		})
	}
}

func TestGrammarRecoveryIsPartial(t *testing.T) {
	broken := map[string]string{
		"html":       "<input id=\"",
		"vue":        "<script setup>function f( {</script>",
		"xml":        "<a><b></a>",
		"dockerfile": "FROM\n",
		"yaml":       "a: \"unterminated\n",
		"php":        "<?php function bad( {",
		"hack":       "<?hh\nfunction bad( {",
		"json":       "{\"x\":[",
		"promql":     "rate(metric[",
	}
	for _, sample := range grammar.Samples {
		t.Run(sample.Lang, func(t *testing.T) {
			text := broken[sample.Lang]
			if text == "" {
				text = sample.Text + "\n({\n"
			}
			w := workspace{sample.Path: text}
			c := managed(t, w)
			const q = "SELECT count(*) FROM nodes WHERE end_byte<start_byte;"
			if got := c.query(t, q, 3); got != "0\n" {
				t.Fatalf("unexpected source rows %q", got)
			}
			if got := c.query(t, "SELECT count(*) FROM coverage WHERE relation='nodes' AND complete=0", 0); got != "1\n" {
				t.Fatalf("missing parser gap %q", got)
			}
			w[sample.Path] = sample.Text
			if got := c.query(t, q, 0); got != "0\n" {
				t.Fatalf("invalid clean input %q", got)
			}
		})
	}
}

var editable = map[string]struct{ path, source string }{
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
	"tsx":        {"a.tsx", "function old(){return 1} function other(){return 2} function View(){return <p>{old()}</p>}"},
	"typescript": {"a.ts", "function old():number{return 1} function other():number{return 2} function run():number{return old()}"},
	"xml":        {"a.xml", `<a xmlns:old="urn:a" xmlns:other="urn:b"><old:x/></a>`},
	"proto":      {"a.proto", `syntax="proto3"; message old {} message other {} message Run { old item = 1; }`},
	"html":       {"a.html", `<label for="old">Name</label><input id="old"><input id="other">`},
	"hcl":        {"a.tf", "locals {\n old = 1\n other = 2\n}\noutput \"value\" { value = local.old }\n"},
	"json":       {"a.json", `{"old":1,"other":2}`},
	"dockerfile": {"Dockerfile", "FROM alpine AS old\nFROM alpine AS other\nCOPY --from=old /a /b\n"},
	"yaml":       {"a.yaml", "a: &old 1\nb: *old\nc: &other 2\n"},
}
