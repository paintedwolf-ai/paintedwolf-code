package gtsqueries

import (
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"

	gts "github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// querySamples exercises definition capture for each curated grammar.
var querySamples = map[string]string{
	"markdown":        "# Title\n\n## Section\n",
	"markdown_inline": "$$x+1$$\n",
	"html":            "<h1>Hi</h1>\n",
	"xml":             "<note><body>x</body></note>\n",
	"dtd":             "<!ELEMENT note (#PCDATA)>\n",
	"rst":             "Title\n=====\n\nbody\n",
	"org":             "* Heading\nbody\n",
	"norg":            "* Heading\n",
	"djot":            "# Heading\n",
	"typst":           "= Heading\n",
	"vimdoc":          "Intro *my-tag*\n\nSECTION\n",
	"bibtex":          "@article{key1,\n  title = {x}\n}\n",
	"jsdoc":           "/**\n * @param foo bar\n */\n",
	"yaml":            "key: value\nother: 1\n",
	"toml":            "a = 1\n[table]\nb = 2\n",
	"json":            "{\"a\": 1, \"b\": 2}\n",
	"json5":           "{a: 1, b: 2}\n",
	"jsonnet":         "{ foo: 1, bar: 2 }\n",
	"ini":             "[section]\nkey = value\n",
	"properties":      "my.key=value\n",
	"editorconfig":    "[*.go]\nindent_style = tab\n",
	"git_config":      "[core]\n\teditor = vim\n",
	"ssh_config":      "Host example\n  HostName 1.2.3.4\n",
	"desktop":         "[Desktop Entry]\nName=App\n",
	"hyprlang":        "general {\n  border = 1\n}\n",
	"kdl":             "title \"Hello\"\n",
	"kconfig":         "config FOO\n\tbool \"foo\"\n",
	"corn":            "{ foo = 1 bar = 2 }\n",
	"cpon":            "{\"foo\": 1}\n",
	"ron":             "Struct(field: 1)\n",
	"pkl":             "foo = 1\nclass Bar {}\n",
	"nickel":          "{ foo = 1 }\n",
	"cue":             "foo: 1\nbar: 2\n",
	"hurl":            "GET https://example.com\n",
	"http":            "GET https://example.com\n",
	"foam":            "FoamFile\n{\n    version 2.0;\n}\n",
	"textproto":       "name: \"x\"\n",
	"csv":             "a,b,c\n1,2,3\n",
	"pem":             "-----BEGIN CERTIFICATE-----\nMIIB\n-----END CERTIFICATE-----\n",
	"dockerfile":      "FROM alpine AS build\n",
	"earthfile":       "build:\n    FROM alpine\n",
	"hcl":             "resource \"aws_s3\" \"b\" {\n}\n",
	"cmake":           "function(my_func)\nendfunction()\n",
	"make":            "target: dep\n\techo hi\nVAR = 1\n",
	"meson":           "project_name = 'x'\n",
	"ninja":           "rule cc\n  command = gcc\n",
	"just":            "build:\n\techo hi\n",
	"nginx":           "worker_processes 1;\n",
	"caddy":           "(mysnippet) {\n  header foo bar\n}\n",
	"gomod":           "module example.com/foo\n\ngo 1.21\n",
	"linkerscript":    "SECTIONS {\n  .text : { *(.text) }\n}\n",
	"bash":            "foo() { echo hi; }\nx=1\n",
	"fish":            "function foo\n  echo hi\nend\n",
	"awk":             "function foo() { print 1 }\n",
	"nushell":         "def foo [] { 1 }\n",
	"powershell":      "function Foo { 1 }\n",
	"tcl":             "proc foo {} { return 1 }\n",
	"perl":            "sub foo { 1 }\npackage Bar;\n",
	"groovy":          "def foo() { 1 }\nclass Bar {}\n",
	"php":             "<?php\nfunction foo() {}\nclass Bar {}\n",
	"twig":            "{% macro foo() %}{% endmacro %}\n",
	"liquid":          "{% assign foo = 1 %}\n",
	"haskell":         "module Main where\nfoo :: Int\nfoo = 1\ndata Bar = Bar\n",
	"ocaml":           "let foo = 1\ntype bar = int\n",
	"elm":             "module Main exposing (..)\nfoo = 1\ntype Bar = Bar\n",
	"purescript":      "module Main where\nfoo = 1\n",
	"fennel":          "(local foo 1)\n",
	"clojure":         "(defn foo [] 1)\n(def bar 2)\n",
	"commonlisp":      "(defun foo () 1)\n",
	"elisp":           "(defun foo () 1)\n",
	"janet":           "(defn foo [] 1)\n(def bar 2)\n",
	"erlang":          "-module(foo).\nbar() -> 1.\n",
	"forth":           ": foo 1 + ;\n",
	"pascal":          "function Foo: Integer;\nbegin\nend;\n",
	"cobol":           "       IDENTIFICATION DIVISION.\n       PROGRAM-ID. HELLO.\n       PROCEDURE DIVISION.\n       MAIN-PARA.\n           STOP RUN.\n",
	"brightscript":    "function Foo() as void\nend function\n",
	"firrtl":          "circuit Top :\n  module Top :\n",
	"verilog":         "module m;\nendmodule\n",
	"vhdl":            "entity foo is\nend entity;\n",
	"wat":             "(module\n  (func $foo))\n",
	"llvm":            "define i32 @foo() {\n  ret i32 0\n}\n",
	"asm":             "main:\n    ret\n",
	"disassembly":     "0x400601 <foo+33>   sub    %r12,%rbp\n",
	"tablegen":        "def Foo;\nclass Bar {}\n",
	"uxntal":          "%foo { #01 }\n",
	"nim":             "proc foo() = discard\ntype Bar = int\n",
	"graphql":         "type Query { hello: String }\n",
	"proto":           "message Foo {\n  string bar = 1;\n}\n",
	"smithy":          "$version: \"2\"\nnamespace example\nstructure Foo {\n}\n",
	"fidl":            "library example;\ntype Foo = struct {};\n",
	"facility":        "service Example {\n}\n",
	"ebnf":            "rule = 'a' | 'b';\n",
	"sparql":          "PREFIX foo: <http://x>\nSELECT * WHERE {}\n",
	"turtle":          "@prefix foo: <http://x> .\n",
	"promql":          "http_requests_total\n",
	"rego":            "package foo\nallow { true }\n",
	"ql":              "class Foo extends int {}\n",
	"sql":             "CREATE TABLE users (id int);\nCREATE VIEW v AS SELECT 1;\n",
	"svelte":          "{#snippet foo()}{/snippet}\n",
	"vue":             "<template><h1>Hi</h1></template>\n",
	"astro":           "<h1>Hi</h1>\n",
	"blade":           "@section('content')\n@endsection\n",
	"heex":            "<div></div>\n",
	"css":             ".foo { color: red; }\n#bar { color: blue; }\n",
	"scss":            "@mixin foo { color: red; }\n.bar { color: blue; }\n",
	"less":            ".foo() { color: red; }\n",
	"ruby":            "class Engine\n  def do_it(a)\n    1\n  end\n  def self.build\n    new\n  end\nend\nmodule M\nend\n",
	"apex":            "public class Engine {\n  public Engine() {}\n  public void run(Integer a) { log(a); }\n}\n",
	"c":               "const unsigned int kNoCellIdx = 1;\nstruct Cell {};\nunion Val { int a; };\nenum Kind { K1 };\ntypedef int MyInt;\nint run(void) { return 0; }\n#define TWICE(x) ((x) * 2)\n",
	"c_sharp":         "class Engine {\n  public Engine() {}\n  void Run(int a) { Log(a); }\n}\ninterface IRun {}\nenum State { Ok }\n",
	"cpp":             "const uint32_t kNoCellIdx = 1;\nclass Cell {};\nstruct Node {};\nunion Val { int a; };\nenum Kind { K1 };\nnamespace core {}\nusing Alias = int;\nint run() { return 0; }\n#define TWICE(x) ((x) * 2)\n",
	"dart":            "class Engine {\n  void run(int a) { log(a); }\n}\n",
	"go":              "package p\nconst Max = 1\nvar Current = 2\ntype Box struct{}\nfunc Run() {}\nfunc (Box) Size() {}\n",
	"hack":            "<?hh\nfunction run(int $a): void { log($a); }\n",
	"java":            "class Engine {\n  Engine() {}\n  void run(int a) { log(a); }\n}\ninterface Runner {}\nenum State { OK }\n",
	"javascript":      "class Engine {\n  run(a) { log(a); }\n}\nfunction top() { return 1; }\nfunction* gen() { yield 1; }\nconst MAX = 1;\n",
	"kotlin":          "class Engine {\n  fun run(a: Int) { log(a) }\n}\ninterface Runner {}\nobject Registry {}\nenum class State { OK }\ntypealias Name = String\n",
	"lua":             "function run(a)\n  log(a)\nend\nfunction M.helper() end\nfunction M:method() end\n",
	"move":            "module 0x1::engine {\n  public fun run(a: u64) { log(a); }\n}\n",
	"python":          "class Engine:\n    def run(self, a):\n        log(a)\n",
	"rust":            "struct Engine;\nenum State { Ok }\ntrait Runner {\n    fn step(&self);\n}\nfn run(a: i32) { log(a); }\nconst MAX: u8 = 1;\nmacro_rules! twice { ($x:expr) => { $x * 2 }; }\n",
	"scala":           "trait Runner\nclass Engine\nobject Registry {\n  def run(a: Int) = { log(a) }\n}\n",
	"solidity":        "contract Engine {\n  function run(uint a) public { log(a); }\n}\n",
	"typescript":      "export const Max = 1;\nexport type Point = { x: number };\nexport interface Runner {}\nexport enum State { Ok }\nexport class Box { size(): number { return 1; } }\nexport function run(): void {}\nexport function* gen() { yield 1; }\n",
	"tsx":             "export const Max = 1;\nexport type Point = { x: number };\nexport interface Runner {}\nexport enum State { Ok }\nexport class Box { size(): number { return 1; } }\nexport function Widget() { return <div />; }\nexport function* gen() { yield 1; }\n",
	"swift":           "class Engine {\n  func run() {}\n}\nstruct Point {}\nprotocol Runner {\n  func step()\n}\ntypealias Name = String\n",
	"elixir":          "defmodule M do\n  def run(a) do\n    1\n  end\n  defp priv do\n    2\n  end\n  def pos(n) when n > 0 do\n    n\n  end\nend\n",
	"julia":           "struct Engine\n  n::Int\nend\nfunction run(a)\n  1\nend\nrun2(x) = x\nmacro twice(x)\n  x\nend\n",
	"r":               "run <- function(a) { 1 }\nf2 = function(b) { 2 }\n",
	"circom":          "template Run() {\n  signal input a;\n}\nfunction f(x) {\n  return x;\n}\n",
	"nix":             "{ foo = 1; bar = 2; }\n",
	"dhall":           "let foo = 1 in foo\n",
	"godot_resource":  "[gd_resource type=\"X\"]\n[resource]\n",
	"cylc":            "[scheduling]\n[[graph]]\n",
	"beancount":       "2020-01-01 open Assets:Cash USD\n",
	"chatito":         "%[greet]\n    hi\n",
	"robot":           "*** Keywords ***\nMy Keyword\n    Log    hi\n",
	"mermaid":         "classDiagram\nclass Foo\n",
	"tmux":            "bind r source-file ~/.tmux.conf\n",
	"todotxt":         "(A) buy milk +shopping\n",
	"enforce":         "class Foo {\n  void Bar() {}\n}\n",
	"eds":             "[section]\nkey = value\n",
	"agda":            "module M where\nfoo : Set\nfoo = ?\n",
	"elsa":            "let foo = \\x -> x\n",
	"regex":           "(?<foo>a)b\n",
	"diff":            "--- a/file.txt\n+++ b/file.txt\n@@ -1 +1 @@\n",
	"comment":         "TODO: do thing\n",
	"gitattributes":   "*.go text\n",
	"dot":             "digraph G { a -> b }\n",
	"ada":             "procedure Hello is\nbegin\n   null;\nend Hello;\n",
	"bass":            "(def foo 1)\n(defn bar [x] x)\n",
	"cooklang":        "Add @flour{2%cups} to bowl.\n",
	"doxygen":         "/**\n * @param x value\n */\n",
	"git_rebase":      "pick a1b2c3 Commit msg\nsquash d4e5f6 Another\n",
	"gitcommit":       "Add feature\n\nBody text here.\n",
	"gitignore":       "*.log\nbuild/\n",
	"ledger":          "2020-01-01 Opening\n    Assets:Cash    $100\n",
	"prolog":          "foo(a, b).\nbar(X) :- foo(X).\n",
	"racket":          "(define (foo x) x)\n(define bar 2)\n",
	"scheme":          "(define (foo x) x)\n(define bar 2)\n",
	"requirements":    "flask==2.0.1\nrequests>=1.0\n",
	"yuck":            "(defwidget foo []\n  (box))\n(defvar bar 1)\n",
	"cairo":           "pub fn f(x: felt252) -> felt252 { x }\n",
}

type expectedDef struct {
	Name string
	Kind string
	Line int
}

var expectedCuratedDefs = map[string][]expectedDef{
	"go": {
		{Name: "Max", Kind: "definition.constant", Line: 2},
		{Name: "Current", Kind: "definition.variable", Line: 3},
		{Name: "Box", Kind: "definition.type", Line: 4},
		{Name: "Run", Kind: "definition.function", Line: 5},
		{Name: "Size", Kind: "definition.method", Line: 6},
	},
	"python": {
		{Name: "Engine", Kind: "definition.class", Line: 1},
		{Name: "run", Kind: "definition.function", Line: 2},
	},
	"rust": {
		{Name: "Engine", Kind: "definition.type", Line: 1},
		{Name: "State", Kind: "definition.type", Line: 2},
		{Name: "Runner", Kind: "definition.type", Line: 3},
		{Name: "step", Kind: "definition.function", Line: 4},
		{Name: "run", Kind: "definition.function", Line: 6},
		{Name: "MAX", Kind: "definition.constant", Line: 7},
		{Name: "twice", Kind: "definition.macro", Line: 8},
	},
	"ruby": {
		{Name: "Engine", Kind: "definition.class", Line: 1},
		{Name: "do_it", Kind: "definition.method", Line: 2},
		{Name: "build", Kind: "definition.method", Line: 5},
		{Name: "M", Kind: "definition.module", Line: 9},
	},
	"java": {
		{Name: "Engine", Kind: "definition.class", Line: 1},
		{Name: "Engine", Kind: "definition.constructor", Line: 2},
		{Name: "run", Kind: "definition.method", Line: 3},
		{Name: "Runner", Kind: "definition.interface", Line: 5},
		{Name: "State", Kind: "definition.type", Line: 6},
	},
	"c_sharp": {
		{Name: "Engine", Kind: "definition.class", Line: 1},
		{Name: "Engine", Kind: "definition.constructor", Line: 2},
		{Name: "Run", Kind: "definition.method", Line: 3},
		{Name: "IRun", Kind: "definition.interface", Line: 5},
		{Name: "State", Kind: "definition.type", Line: 6},
	},
	"c": {
		{Name: "kNoCellIdx", Kind: "definition.constant", Line: 1},
		{Name: "Cell", Kind: "definition.type", Line: 2},
		{Name: "Val", Kind: "definition.type", Line: 3},
		{Name: "Kind", Kind: "definition.type", Line: 4},
		{Name: "MyInt", Kind: "definition.type", Line: 5},
		{Name: "run", Kind: "definition.function", Line: 6},
		{Name: "TWICE", Kind: "definition.macro", Line: 7},
	},
	"cpp": {
		{Name: "kNoCellIdx", Kind: "definition.constant", Line: 1},
		{Name: "Cell", Kind: "definition.class", Line: 2},
		{Name: "Node", Kind: "definition.type", Line: 3},
		{Name: "Val", Kind: "definition.type", Line: 4},
		{Name: "Kind", Kind: "definition.type", Line: 5},
		{Name: "core", Kind: "definition.module", Line: 6},
		{Name: "Alias", Kind: "definition.type", Line: 7},
		{Name: "run", Kind: "definition.function", Line: 8},
		{Name: "TWICE", Kind: "definition.macro", Line: 9},
	},
	"javascript": {
		{Name: "Engine", Kind: "definition.class", Line: 1},
		{Name: "run", Kind: "definition.method", Line: 2},
		{Name: "top", Kind: "definition.function", Line: 4},
		{Name: "gen", Kind: "definition.function", Line: 5},
		{Name: "MAX", Kind: "definition.constant", Line: 6},
	},
	"typescript": {
		{Name: "Max", Kind: "definition.constant", Line: 1},
		{Name: "Point", Kind: "definition.type", Line: 2},
		{Name: "Runner", Kind: "definition.interface", Line: 3},
		{Name: "State", Kind: "definition.type", Line: 4},
		{Name: "Box", Kind: "definition.class", Line: 5},
		{Name: "size", Kind: "definition.method", Line: 5},
		{Name: "run", Kind: "definition.function", Line: 6},
		{Name: "gen", Kind: "definition.function", Line: 7},
	},
	"tsx": {
		{Name: "Max", Kind: "definition.constant", Line: 1},
		{Name: "Point", Kind: "definition.type", Line: 2},
		{Name: "Runner", Kind: "definition.interface", Line: 3},
		{Name: "State", Kind: "definition.type", Line: 4},
		{Name: "Box", Kind: "definition.class", Line: 5},
		{Name: "size", Kind: "definition.method", Line: 5},
		{Name: "Widget", Kind: "definition.function", Line: 6},
		{Name: "gen", Kind: "definition.function", Line: 7},
	},
	"kotlin": {
		{Name: "Engine", Kind: "definition.class", Line: 1},
		{Name: "run", Kind: "definition.function", Line: 2},
		{Name: "Runner", Kind: "definition.interface", Line: 4},
		{Name: "Registry", Kind: "definition.object", Line: 5},
		{Name: "State", Kind: "definition.enum", Line: 6},
		{Name: "OK", Kind: "definition.enum_member", Line: 6},
		{Name: "Name", Kind: "definition.type", Line: 7},
	},
	"lua": {
		{Name: "run", Kind: "definition.function", Line: 1},
		{Name: "helper", Kind: "definition.method", Line: 4},
		{Name: "method", Kind: "definition.method", Line: 5},
	},
	"swift": {
		{Name: "Engine", Kind: "definition.class", Line: 1},
		{Name: "run", Kind: "definition.function", Line: 2},
		{Name: "Point", Kind: "definition.type", Line: 4},
		{Name: "Runner", Kind: "definition.interface", Line: 5},
		{Name: "step", Kind: "definition.method", Line: 6},
		{Name: "Name", Kind: "definition.type", Line: 8},
	},
	"elixir": {
		{Name: "M", Kind: "definition.module", Line: 1},
		{Name: "run", Kind: "definition.function", Line: 2},
		{Name: "priv", Kind: "definition.function", Line: 5},
		{Name: "pos", Kind: "definition.function", Line: 8},
	},
	"julia": {
		{Name: "Engine", Kind: "definition.type", Line: 1},
		{Name: "run", Kind: "definition.function", Line: 4},
		{Name: "run2", Kind: "definition.function", Line: 7},
		{Name: "twice", Kind: "definition.macro", Line: 8},
	},
	"r": {
		{Name: "run", Kind: "definition.function", Line: 1},
		{Name: "f2", Kind: "definition.function", Line: 2},
	},
}

func collectDefs(lang *gts.Language, query, sample string) ([]expectedDef, error) {
	tg, err := gts.NewTagger(lang, query)
	if err != nil {
		return nil, err
	}
	var out []expectedDef
	for _, tag := range tg.Tag([]byte(sample)) {
		if strings.HasPrefix(tag.Kind, "definition.") {
			out = append(out, expectedDef{
				Name: tag.Name,
				Kind: tag.Kind,
				Line: int(tag.NameRange.StartPoint.Row) + 1,
			})
		}
	}
	return out, nil
}

// splitQueryPatterns splits a tree-sitter query into its top-level S-expression patterns.
func splitQueryPatterns(query string) []string {
	var patterns []string
	var cur strings.Builder
	depth := 0
	inString := false
	escaped := false
	inComment := false
	for i := 0; i < len(query); i++ {
		ch := query[i]
		if inComment {
			if ch == '\n' {
				inComment = false
				if depth > 0 {
					cur.WriteByte(ch)
				}
			}
			continue
		}
		if inString {
			cur.WriteByte(ch)
			if escaped {
				escaped = false
			} else if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case ';':
			inComment = true
		case '"':
			inString = true
			cur.WriteByte(ch)
		case '(':
			depth++
			cur.WriteByte(ch)
		case ')':
			depth--
			cur.WriteByte(ch)
		default:
			if depth == 0 && (ch == '\n' || ch == '\r') {
				if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
					patterns = append(patterns, trimmed)
					cur.Reset()
				}
				continue
			}
			if depth > 0 || cur.Len() > 0 || (ch != ' ' && ch != '\t') {
				cur.WriteByte(ch)
			}
		}
	}
	if trimmed := strings.TrimSpace(cur.String()); trimmed != "" {
		patterns = append(patterns, trimmed)
	}
	return patterns
}

// Queries need both valid node types and a definition match.
func TestCuratedQueries(t *testing.T) {
	for name, query := range allCuratedQueries() {
		query := strings.TrimSpace(query)
		t.Run(name, func(t *testing.T) {
			if query == "" {
				t.Fatal("empty query")
			}
			sample, ok := querySamples[name]
			if !ok {
				t.Fatal("no sample in querySamples")
			}
			entry := grammars.DetectLanguageByName(name)
			if entry == nil || entry.Language() == nil {
				t.Fatal("no grammar registered")
			}
			if strings.TrimSpace(entry.TagsQuery) != query {
				t.Fatalf("registered TagsQuery differs from curated query for %s", name)
			}
			lang := entry.Language()

			if _, err := gts.NewQuery(entry.TagsQuery, lang); err != nil {
				t.Fatalf("query does not compile: %v", err)
			}

			got, err := collectDefs(lang, entry.TagsQuery, sample)
			if err != nil {
				t.Fatalf("tagger: %v", err)
			}
			if len(got) == 0 {
				t.Fatal("sample produced no definition tags")
			}
			for _, d := range got {
				if strings.TrimSpace(d.Name) == "" || d.Line < 1 {
					t.Fatalf("invalid definition tag: %+v", d)
				}
			}

			if want, hasExpected := expectedCuratedDefs[name]; hasExpected {
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("definitions mismatch:\ngot:  %+v\nwant: %+v", got, want)
				}
				patterns := splitQueryPatterns(entry.TagsQuery)
				if len(patterns) > 1 {
					for i := range patterns {
						reduced := make([]string, 0, len(patterns)-1)
						for j, p := range patterns {
							if j != i {
								reduced = append(reduced, p)
							}
						}
						after, err := collectDefs(lang, strings.Join(reduced, "\n"), sample)
						if err != nil {
							t.Fatalf("reduced query without pattern %d failed: %v", i, err)
						}
						if reflect.DeepEqual(after, got) {
							t.Fatalf("removing pattern %d (%q) did not change definitions %+v; sample does not exercise this pattern", i, patterns[i], got)
						}
					}
				}
			}
		})
	}
}

func TestRQueryDefinesOnlyAssignments(t *testing.T) {
	entry := grammars.DetectLanguageByName("r")
	if entry == nil || entry.Language() == nil {
		t.Fatal("r grammar not registered")
	}
	query := allCuratedQueries()["r"]
	tg, err := gts.NewTagger(entry.Language(), query)
	if err != nil {
		t.Fatalf("tagger: %v", err)
	}
	src := []byte("alpha <- function(x) x\nbeta <<- function(x) x\ngamma = function(x) x\nrun + function(a) 1\n")
	var names []string
	for _, tag := range tg.Tag(src) {
		if strings.HasPrefix(tag.Kind, "definition.") {
			names = append(names, tag.Name)
		}
	}
	want := []string{"alpha", "beta", "gamma"}
	if len(names) != len(want) || names[0] != want[0] || names[1] != want[1] || names[2] != want[2] {
		t.Fatalf("R definitions = %v, want %v (non-assignment binary_operator must not define)", names, want)
	}
}

// TestNoOrphanSamples keeps samples aligned with queries.
func TestNoOrphanSamples(t *testing.T) {
	curated := allCuratedQueries()
	for name := range querySamples {
		if _, ok := curated[name]; !ok {
			t.Errorf("%s: sample has no corresponding query in curated tags queries", name)
		}
	}
}

// Grammars without nameable definitions are exempt from tag queries.
func TestEveryGrammarHasTags(t *testing.T) {
	testutil.SkipIfShort(t, "walks every shipped tree-sitter grammar")
	noDefinitions := map[string]bool{
		"eex":               true, // embedded Elixir, markup shell only
		"embedded_template": true, // ERB/EJS, markup shell only
		"jinja2":            true, // expression grammar, no statement defs
		"pug":               true, // indentation grammar, mixins do not parse standalone
		"wolfram":           true, // only generic prefix/infix/call nodes
	}
	for _, entry := range grammars.AllLanguages() {
		if noDefinitions[entry.Name] {
			continue
		}
		if strings.TrimSpace(grammars.ResolveTagsQuery(entry)) == "" {
			t.Errorf("%s: no tags query (add a curated query in queries.go or add to the noDefinitions exception set)", entry.Name)
		}
	}
}

func TestCAndCPPQueriesCaptureDefinitionsNotUses(t *testing.T) {
	captureNames := func(t *testing.T, langName, src string) map[string][]uint32 {
		t.Helper()
		entry := grammars.DetectLanguageByName(langName)
		if entry == nil {
			t.Fatalf("missing grammar %s", langName)
		}
		lang := entry.Language()
		q, err := gts.NewQuery(generalTagsQueries[langName], lang)
		testutil.FailErr(t, "compile "+langName+" query", err)
		parser := gts.NewParser(lang)
		tree, err := parser.Parse([]byte(src))
		testutil.FailErr(t, "parse "+langName, err)
		defer tree.Release()
		out := make(map[string][]uint32)
		for _, m := range q.Execute(tree) {
			for _, cap := range m.Captures {
				if cap.Name == "name" {
					name := cap.Node.Text([]byte(src))
					out[name] = append(out[name], cap.Node.StartPoint().Row+1)
				}
			}
		}
		return out
	}

	cSrc := `struct device;
struct device {
	int id;
};
int open_dev(struct device *d);
int close_dev(struct device *d);
struct device *alloc_dev(void);
typedef struct raw_buf buf_t;
enum mode { MODE_A = 1 };
enum mode current_mode(enum mode m);
union payload { int i; };
union payload read_payload(union payload *p);
`
	cCaps := captureNames(t, "c", cSrc)
	if rows := cCaps["device"]; len(rows) != 1 || rows[0] != 2 {
		t.Fatalf("C device captures = %v, want single definition at line 2", rows)
	}
	if rows := cCaps["raw_buf"]; len(rows) != 0 {
		t.Fatalf("C raw_buf captures = %v, want none", rows)
	}
	if rows := cCaps["buf_t"]; len(rows) != 1 || rows[0] != 8 {
		t.Fatalf("C buf_t captures = %v, want single typedef at line 8", rows)
	}
	if rows := cCaps["mode"]; len(rows) != 1 || rows[0] != 9 {
		t.Fatalf("C mode captures = %v, want single enum definition at line 9", rows)
	}
	if rows := cCaps["payload"]; len(rows) != 1 || rows[0] != 11 {
		t.Fatalf("C payload captures = %v, want single union definition at line 11", rows)
	}

	cppSrc := `class Widget;
class Widget {
public:
	int id;
};
void draw(class Widget *w);
struct Node;
struct Node {
	int v;
};
void walk(struct Node *n, struct Node *m, struct Node *k);
enum Color { Red };
enum Color paint(enum Color c);
`
	cppCaps := captureNames(t, "cpp", cppSrc)
	if rows := cppCaps["Widget"]; len(rows) != 1 || rows[0] != 2 {
		t.Fatalf("C++ Widget captures = %v, want single class definition at line 2", rows)
	}
	if rows := cppCaps["Node"]; len(rows) != 1 || rows[0] != 8 {
		t.Fatalf("C++ Node captures = %v, want single struct definition at line 8", rows)
	}
	if rows := cppCaps["Color"]; len(rows) != 1 || rows[0] != 12 {
		t.Fatalf("C++ Color captures = %v, want single enum definition at line 12", rows)
	}
}
