package repomap_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
)

type a4LanguageFixture struct {
	lang         string
	filename     string
	src          string
	wantUnitName string // expected named structural unit (or "" for anonymous-only check)
	wantCall     string // expected @reference.call name for callable languages
	callOnlySrc  string // call-only file with no definitions (for callable languages)
	lookalikeSrc string // comments/strings/types that must not yield @reference.call
}

// a4LanguageFixtures binds every language in filekind.SupportedLanguages()
// (exact set equality) plus the tsx dialect to real production detection.
var a4LanguageFixtures = []a4LanguageFixture{
	{
		lang: "apex", filename: "Engine.cls",
		src:          "public class Engine {\n    public void run(Integer a) {\n        helper(a);\n    }\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "public class Caller {\n    { helper(1); }\n}\n",
		lookalikeSrc: "public class Look {\n    // helper(1)\n    String s = 'helper(1)';\n}\n",
	},
	{
		lang: "bash", filename: "run.sh",
		src:          "run() {\n  helper \"$1\"\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper 42\n",
		lookalikeSrc: "# helper 42\necho \"helper 42\"\n",
	},
	{
		lang: "c", filename: "engine.c",
		src:          "void run(int a) {\n    helper(a);\n    ctx.finish(a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "int x = helper(1);\n",
		lookalikeSrc: "/* helper(1) */\nconst char *s = \"helper(1)\";\n",
	},
	{
		lang: "c_sharp", filename: "Engine.cs",
		src:          "class Engine {\n    void Run(int a) {\n        Helper(a);\n        svc.Finish(a);\n    }\n}\n",
		wantUnitName: "Run", wantCall: "Helper",
		callOnlySrc:  "var x = Helper(1);\n",
		lookalikeSrc: "// Helper(1)\nstring s = \"Helper(1)\";\n",
	},
	{
		lang: "cairo", filename: "engine.cairo",
		src:          "fn run(a: felt252) {\n    helper(a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "const X: felt252 = helper(1);\n",
		lookalikeSrc: "// helper(1)\nconst S: felt252 = 'helper';\n",
	},
	{
		lang: "circom", filename: "engine.circom",
		src:          "function run(x) {\n    return helper(x);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "component main = helper();\n",
		lookalikeSrc: "// helper(1)\nvar y = 1;\n",
	},
	{
		lang: "clojure", filename: "engine.clj",
		src:          "(defn run [a]\n  (helper a))\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "(helper 1)\n",
		lookalikeSrc: "; (helper 1)\n\"(helper 1)\"\n",
	},
	{
		lang: "commonlisp", filename: "engine.lisp",
		src:          "(defun run (a)\n  (helper a))\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "(helper 1)\n",
		lookalikeSrc: "; (helper 1)\n\"(helper 1)\"\n",
	},
	{
		lang: "cpp", filename: "engine.cpp",
		src:          "int run(int a) {\n    helper(a);\n    ns::finish(a);\n    return a;\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "int x = helper(1);\n",
		lookalikeSrc: "// helper(1)\nconst char* s = \"helper(1)\";\n",
	},
	{
		lang: "dart", filename: "engine.dart",
		src:          "void run(int a) {\n  helper(a);\n  svc.finish(a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "final x = helper(1);\n",
		lookalikeSrc: "// helper(1)\nfinal s = 'helper(1)';\n",
	},
	{
		lang: "dockerfile", filename: "Dockerfile",
		src:          "FROM alpine:3.20 AS build\nRUN apk add --no-cache \\\n    curl\n",
		wantUnitName: "alpine",
	},
	{
		lang: "elixir", filename: "engine.ex",
		src:          "defmodule Engine do\n  def run(a) do\n    helper(a)\n    Mod.finish(a)\n  end\nend\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1)\n",
		lookalikeSrc: "# helper(1)\n\"helper(1)\"\n",
	},
	{
		lang: "go", filename: "engine.go",
		src:          "package engine\n\nfunc Run(a int) {\n\thelper(a)\n\tsvc.Finish(a)\n}\n",
		wantUnitName: "Run", wantCall: "helper",
		callOnlySrc:  "package engine\n\nvar _ = helper(1)\n",
		lookalikeSrc: "package engine\n\n// helper(1)\nvar s = \"helper(1)\"\n",
	},
	{
		lang: "groovy", filename: "build.gradle",
		src:          "def run(a) {\n  helper(a)\n  svc.finish(a)\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1)\n",
		lookalikeSrc: "// helper(1)\ndef s = \"helper(1)\"\n",
	},
	{
		lang: "hack", filename: "engine.hack",
		src:          "<?hh\nfunction run(int $a): void {\n  helper($a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "<?hh\nhelper(1);\n",
		lookalikeSrc: "<?hh\n// helper(1)\n$s = 'helper(1)';\n",
	},
	{
		lang: "hcl", filename: "main.tf",
		src:          "resource \"aws_s3_bucket\" \"logs\" {\n  bucket = \"my-logs\"\n  acl    = \"private\"\n}\n",
		wantUnitName: "resource",
	},
	{
		lang: "html", filename: "index.html",
		src:          "<html>\n<body>\n<h1>Title</h1>\n<script>\nfunction run() {\n  helper(1);\n}\n</script>\n</body>\n</html>\n",
		wantUnitName: "h1",
	},
	{
		lang: "java", filename: "Engine.java",
		src:          "class Engine {\n    void run(int a) {\n        helper(a);\n        svc.finish(a);\n    }\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "class Caller {\n    int x = helper(1);\n}\n",
		lookalikeSrc: "class Look {\n    // helper(1)\n    String s = \"helper(1)\";\n}\n",
	},
	{
		lang: "javascript", filename: "engine.mjs",
		src:          "function run(a) {\n  helper(a);\n  svc.finish(a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1);\n",
		lookalikeSrc: "// helper(1)\nconst s = 'helper(1)';\n",
	},
	{
		lang: "json", filename: "config.json",
		src:          "{\n  \"server\": {\n    \"host\": \"localhost\",\n    \"port\": 8080\n  }\n}\n",
		wantUnitName: "server.host",
	},
	{
		lang: "jsonnet", filename: "engine.libsonnet",
		src:          "local run(a) =\n  helper(a) + 1;\n{\n  out: run(1),\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1)\n",
		lookalikeSrc: "// helper(1)\n\"helper(1)\"\n",
	},
	{
		lang: "julia", filename: "engine.jl",
		src:          "function run(a)\n  helper(a)\n  Mod.finish(a)\nend\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1)\n",
		lookalikeSrc: "# helper(1)\ns = \"helper(1)\"\n",
	},
	{
		lang: "kotlin", filename: "engine.kts",
		src:          "fun run(a: Int) {\n    helper(a)\n    svc.finish(a)\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "val x = helper(1)\n",
		lookalikeSrc: "// helper(1)\nval s = \"helper(1)\"\n",
	},
	{
		lang: "lua", filename: "engine.lua",
		src:          "function run(a)\n  helper(a)\n  svc:finish(a)\nend\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1)\n",
		lookalikeSrc: "-- helper(1)\nlocal s = \"helper(1)\"\n",
	},
	{
		lang: "move", filename: "engine.move",
		src:          "module 0x1::engine {\n    public fun run(a: u64) {\n        helper(a);\n    }\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "module 0x1::caller {\n    const X: u64 = helper(1);\n}\n",
		lookalikeSrc: "module 0x1::look {\n    // helper(1)\n    const X: u64 = 1;\n}\n",
	},
	{
		lang: "ocaml", filename: "engine.ml",
		src:          "let run a =\n  helper a\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "let _ = helper 1\n",
		lookalikeSrc: "(* helper 1 *)\nlet _ = \"helper 1\"\n",
	},
	{
		lang: "perl", filename: "engine.pl",
		src:          "sub run {\n  helper($a);\n  $svc->finish($a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1);\n",
		lookalikeSrc: "# helper(1)\nmy $s = 'helper(1)';\n",
	},
	{
		lang: "php", filename: "engine.php",
		src:          "<?php\nfunction run($a) {\n  helper($a);\n  $svc->finish($a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "<?php\nhelper(1);\n",
		lookalikeSrc: "<?php\n// helper(1)\n$s = 'helper(1)';\n",
	},
	{
		lang: "powershell", filename: "engine.ps1",
		src:          "function Invoke-Run {\n  Invoke-Helper 1\n  $svc.Finish(2)\n}\n",
		wantUnitName: "Invoke-Run", wantCall: "Invoke-Helper",
		callOnlySrc:  "Invoke-Helper 1\n",
		lookalikeSrc: "# Invoke-Helper 1\n$s = 'Invoke-Helper 1'\n",
	},
	{
		lang: "promql", filename: "alerts.promql",
		src:          "sum(\n  rate(http_requests_total[5m])\n)\n",
		wantUnitName: "http_requests_total",
	},
	{
		lang: "proto", filename: "api.proto",
		src:          "syntax = \"proto3\";\nmessage Engine {\n  string id = 1;\n}\n",
		wantUnitName: "Engine",
	},
	{
		lang: "python", filename: "engine.py",
		src:          "def run(a):\n    helper(a)\n    svc.finish(a)\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1)\n",
		lookalikeSrc: "# helper(1)\ns = 'helper(1)'\n",
	},
	{
		lang: "ql", filename: "engine.ql",
		src:          "predicate run(int x) {\n  helper(x)\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "from int x where helper(x) select x\n",
		lookalikeSrc: "// helper(x)\nfrom string s where s = \"helper(x)\" select s\n",
	},
	{
		lang: "r", filename: "engine.R",
		src:          "run <- function(a) {\n  helper(a)\n  pkg::finish(a)\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1)\n",
		lookalikeSrc: "# helper(1)\ns <- \"helper(1)\"\n",
	},
	{
		lang: "ruby", filename: "engine.rb",
		src:          "def run(a)\n  helper(a)\n  svc.finish(a)\nend\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1)\n",
		lookalikeSrc: "# helper(1)\ns = 'helper(1)'\n",
	},
	{
		lang: "rust", filename: "engine.rs",
		src:          "fn run(a: i32) {\n    helper(a);\n    svc.finish(a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "const X: i32 = helper(1);\n",
		lookalikeSrc: "// helper(1)\nconst S: &str = \"helper(1)\";\n",
	},
	{
		lang: "scala", filename: "Engine.scala",
		src:          "object Engine {\n  def run(a: Int) = {\n    helper(a)\n    svc.finish(a)\n  }\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "val x = helper(1)\n",
		lookalikeSrc: "// helper(1)\nval s = \"helper(1)\"\n",
	},
	{
		lang: "scheme", filename: "engine.scm",
		src:          "(define (run a)\n  (helper a))\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "(helper 1)\n",
		lookalikeSrc: "; (helper 1)\n\"(helper 1)\"\n",
	},
	{
		lang: "solidity", filename: "Engine.sol",
		src:          "contract Engine {\n  function run(uint a) public {\n    helper(a);\n    svc.finish(a);\n  }\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "contract Caller {\n  uint x = helper(1);\n}\n",
		lookalikeSrc: "contract Look {\n  // helper(1)\n  string s = \"helper(1)\";\n}\n",
	},
	{
		lang: "swift", filename: "Engine.swift",
		src:          "func run(_ a: Int) {\n    helper(a)\n    svc.finish(a)\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "let x = helper(1)\n",
		lookalikeSrc: "// helper(1)\nlet s = \"helper(1)\"\n",
	},
	{
		lang: "typescript", filename: "engine.ts",
		src:          "export function run(a: number): void {\n  helper(a);\n  svc.finish(a);\n}\n",
		wantUnitName: "run", wantCall: "helper",
		callOnlySrc:  "helper(1);\n",
		lookalikeSrc: "// helper(1)\nconst s: string = 'helper(1)';\n",
	},
	{
		lang: "tsx", filename: "Widget.tsx",
		src:          "export function Widget() {\n  helper(1);\n  return <div />;\n}\n",
		wantUnitName: "Widget", wantCall: "helper",
		callOnlySrc:  "helper(1);\n",
		lookalikeSrc: "// helper(1)\nconst s = 'helper(1)';\n",
	},
	{
		lang: "vue", filename: "App.vue",
		src:          "<template>\n  <div>hello</div>\n</template>\n<script lang=\"ts\">\nfunction run() {\n  helper(1);\n}\n</script>\n",
		wantUnitName: "template",
	},
	{
		lang: "xml", filename: "config.xml",
		src:          "<root>\n  <item id=\"1\">\n    <name>wolf</name>\n  </item>\n</root>\n",
		wantUnitName: "root",
	},
	{
		lang: "yaml", filename: "config.yml",
		src:          "server:\n  host: localhost\n  port: 8080\n",
		wantUnitName: "server.host",
	},
}

func TestA4LanguageInventoryExactSetEquality(t *testing.T) {
	supported := filekind.SupportedLanguages()
	want := make(map[string]bool, len(supported)+1)
	for _, lang := range supported {
		want[lang] = true
	}
	want["tsx"] = true

	got := make(map[string]bool, len(a4LanguageFixtures))
	for _, f := range a4LanguageFixtures {
		if got[f.lang] {
			t.Errorf("duplicate fixture for language %q", f.lang)
		}
		got[f.lang] = true
	}
	var missing, extra []string
	for lang := range want {
		if !got[lang] {
			missing = append(missing, lang)
		}
	}
	for lang := range got {
		if !want[lang] {
			extra = append(extra, lang)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	if len(missing) > 0 || len(extra) > 0 {
		t.Fatalf("A4 fixture set mismatch with filekind.SupportedLanguages()+tsx: missing=%v extra=%v", missing, extra)
	}
}

func TestA4SupportedLanguageMatrix(t *testing.T) {
	for _, fx := range a4LanguageFixtures {
		t.Run(fx.lang, func(t *testing.T) {
			out := repomap.TagsFromBytes(t.Context(), fx.filename, []byte(fx.src))
			if out.Language != fx.lang {
				t.Fatalf("detected language = %q, want %q (skip=%+v failure=%v)", out.Language, fx.lang, out.Skip, out.Failure)
			}
			if out.Failure != nil {
				t.Fatalf("unexpected parse failure: %v", out.Failure)
			}

			// Verify at least one multiline structural unit with valid 1-based inclusive bounds.
			hasMultiline := false
			hasNamedUnit := false
			for _, u := range out.Units {
				if u.FirstLine < 1 || u.LastLine < u.FirstLine {
					t.Fatalf("invalid unit line span: %+v", u)
				}
				if u.LastLine > u.FirstLine {
					hasMultiline = true
				}
				if fx.wantUnitName != "" && u.Named && u.Name == fx.wantUnitName {
					hasNamedUnit = true
				}
			}
			if !hasMultiline {
				t.Errorf("expected at least one multiline structural unit for %s, got %+v", fx.lang, out.Units)
			}
			if fx.wantUnitName != "" && !hasNamedUnit {
				t.Errorf("expected named structural unit %q for %s, got %+v", fx.wantUnitName, fx.lang, out.Units)
			}

			if filekind.IsCallableLanguage(fx.lang) {
				if !hasCallNamed(out.Calls, fx.lang, fx.wantCall) {
					t.Errorf("expected call capture %q in %s, got %+v", fx.wantCall, fx.lang, out.Calls)
				}
				if len(out.Callables) == 0 {
					t.Errorf("expected callable fact for %s, got none", fx.lang)
				}
				// Verify call-only file retains @reference.call before no-definition early return.
				if fx.callOnlySrc != "" {
					callOnly := repomap.TagsFromBytes(t.Context(), fx.filename, []byte(fx.callOnlySrc))
					if !hasCallNamed(callOnly.Calls, fx.lang, fx.wantCall) {
						t.Errorf("call-only file for %s lost call %q: calls=%+v skip=%+v", fx.lang, fx.wantCall, callOnly.Calls, callOnly.Skip)
					}
				}
				// Verify comments/strings do not produce false @reference.call captures.
				if fx.lookalikeSrc != "" {
					look := repomap.TagsFromBytes(t.Context(), fx.filename, []byte(fx.lookalikeSrc))
					if hasCallNamed(look.Calls, fx.lang, fx.wantCall) {
						t.Errorf("lookalike comment/string for %s produced false call %q: %+v", fx.lang, fx.wantCall, look.Calls)
					}
				}
			} else {
				// Declarative formats (excluding embedded script blocks in HTML/Vue) must not invent call rows.
				if fx.lang != "html" && fx.lang != "vue" && len(out.Calls) > 0 {
					t.Errorf("declarative format %s produced unexpected calls: %+v", fx.lang, out.Calls)
				}
			}
		})
	}
}

func hasCallNamed(calls []repomap.CallReference, lang, want string) bool {
	for _, c := range calls {
		if filekind.SameIdentifier(lang, c.Name, lang, want) && c.Line >= 1 {
			return true
		}
	}
	return false
}

func TestA4EmbeddedHostLineMapping(t *testing.T) {
	htmlSrc := "<html>\n<body>\n<script>\nfunction greet() {\n  notify(1);\n}\n</script>\n</body>\n</html>\n"
	out := repomap.TagsFromBytes(t.Context(), "page.html", []byte(htmlSrc))
	foundUnit := false
	for _, u := range out.Units {
		if u.Named && u.Name == "greet" && u.FirstLine == 4 && u.LastLine == 6 {
			foundUnit = true
		}
	}
	if !foundUnit {
		t.Fatalf("expected host-mapped embedded function greet at lines 4-6, got units=%+v", out.Units)
	}
	foundCall := false
	for _, c := range out.Calls {
		if c.Name == "notify" && c.Line == 5 {
			foundCall = true
		}
	}
	if !foundCall {
		t.Fatalf("expected host-mapped embedded call notify at line 5, got calls=%+v", out.Calls)
	}
}

func TestA4TopLevelCollectionsAndEdgeLineEndings(t *testing.T) {
	// Top-level JSON array with CRLF and no trailing newline.
	jsonArr := "[\r\n  1,\r\n  2,\r\n  3\r\n]"
	out := repomap.TagsFromBytes(t.Context(), "items.json", []byte(jsonArr))
	foundArr := false
	for _, u := range out.Units {
		if u.Kind == "array" && u.FirstLine == 1 && u.LastLine == 5 {
			foundArr = true
		}
	}
	if !foundArr {
		t.Fatalf("expected top-level JSON array unit 1-5, got %+v", out.Units)
	}

	// Exclusive end at column 0 maps to preceding occupied line.
	first, last := repomap.InclusiveLineSpan(0, 10, 2, 5, 0)
	if first != 3 || last != 5 {
		t.Fatalf("InclusiveLineSpan exclusive col 0 = (%d,%d), want (3,5)", first, last)
	}
}

func TestA4MarkdownSectionExtents(t *testing.T) {
	var b strings.Builder
	for i := 1; i <= 50; i++ {
		fmt.Fprintf(&b, "intro line %d\n", i)
	}
	b.WriteString("## Target Section\n") // line 51
	for i := 52; i <= 60; i++ {
		fmt.Fprintf(&b, "body line %d\n", i)
	}
	b.WriteString("```md\n## Fake Heading Inside Fence\n```\n") // lines 61-63
	b.WriteString("### Nested Sub\n")                           // line 64
	for i := 65; i <= 68; i++ {
		fmt.Fprintf(&b, "sub line %d\n", i)
	}
	b.WriteString("## Next Peer\n") // line 69
	b.WriteString("peer body\n")    // line 70

	out := repomap.TagsFromBytes(t.Context(), "guide.md", []byte(b.String()))
	if out.Language != "markdown" {
		t.Fatalf("language = %q, want markdown", out.Language)
	}
	if len(out.Calls) != 0 {
		t.Fatalf("markdown must never produce calls: %+v", out.Calls)
	}
	byName := map[string]repomap.StructuralUnit{}
	for _, u := range out.Units {
		byName[u.Name] = u
	}
	if _, fake := byName["Fake Heading Inside Fence"]; fake {
		t.Fatal("fenced code heading lookalike must be ignored")
	}
	target, ok := byName["Target Section"]
	if !ok || target.FirstLine != 51 || target.LastLine != 68 {
		t.Fatalf("Target Section = %+v, want 51-68", target)
	}
	sub, ok := byName["Nested Sub"]
	if !ok || sub.FirstLine != 64 || sub.LastLine != 68 {
		t.Fatalf("Nested Sub = %+v, want 64-68", sub)
	}
	peer, ok := byName["Next Peer"]
	if !ok || peer.FirstLine != 69 || peer.LastLine != 70 {
		t.Fatalf("Next Peer = %+v, want 69-70", peer)
	}

	// Setext headings with underline and EOF without newline.
	setext := "Top\n===\n\nLine 4\n\nSub\n---\nLine 8"
	sout := repomap.TagsFromBytes(t.Context(), "setext.md", []byte(setext))
	smap := map[string]repomap.StructuralUnit{}
	for _, u := range sout.Units {
		smap[u.Name] = u
	}
	if u := smap["Top"]; u.FirstLine != 1 || u.LastLine != 8 {
		t.Fatalf("Setext Top = %+v, want 1-8", u)
	}
	if u := smap["Sub"]; u.FirstLine != 6 || u.LastLine != 8 {
		t.Fatalf("Setext Sub = %+v, want 6-8", u)
	}
}

func TestA4CallableHeaderAndBodyChangeAttribution(t *testing.T) {
	baseGo := "package p\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	commentOnlyGo := "package p\n\n// doc\nfunc Compute(x int) int {\n\t// comment\n\treturn x + 1\n}\n"
	bodyEditGo := "package p\n\nfunc Compute(x int) int {\n\treturn x + 2\n}\n"
	sigEditGo := "package p\n\nfunc Compute(x int, y int) int {\n\treturn x + 1\n}\n"
	renamedGo := "package p\n\nfunc ComputeV2(x int) int {\n\treturn x + 1\n}\n"

	base := repomap.TagsFromBytes(t.Context(), "p.go", []byte(baseGo))
	commentOnly := repomap.TagsFromBytes(t.Context(), "p.go", []byte(commentOnlyGo))
	bodyEdit := repomap.TagsFromBytes(t.Context(), "p.go", []byte(bodyEditGo))
	sigEdit := repomap.TagsFromBytes(t.Context(), "p.go", []byte(sigEditGo))
	renamed := repomap.TagsFromBytes(t.Context(), "p.go", []byte(renamedGo))

	if ch := repomap.DiffCallables("go", base.Callables, commentOnly.Callables); len(ch) != 0 {
		t.Fatalf("comment-only edit produced changes: %+v", ch)
	}
	if ch := repomap.DiffCallables("go", base.Callables, bodyEdit.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableBodyChanged || ch[0].Name != "Compute" {
		t.Fatalf("body edit = %+v, want single body_changed Compute", ch)
	}
	if ch := repomap.DiffCallables("go", base.Callables, sigEdit.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableSignatureChanged || ch[0].Name != "Compute" {
		t.Fatalf("signature edit = %+v, want single signature_changed Compute", ch)
	}
	if ch := repomap.DiffCallables("go", base.Callables, renamed.Callables); len(ch) != 2 || ch[0].Kind != repomap.CallableRemoved || ch[0].Name != "Compute" || ch[1].Kind != repomap.CallableCreated || ch[1].Name != "ComputeV2" {
		t.Fatalf("rename diff = %+v, want removed Compute + created ComputeV2", ch)
	}
	// Absent -> present creation.
	if ch := repomap.DiffCallables("go", nil, base.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableCreated || ch[0].Name != "Compute" {
		t.Fatalf("absent->present = %+v, want created Compute", ch)
	}

	// Python semantic decorator change must trigger signature_changed.
	pyA := "@route(\"/v1\")\ndef handle(req):\n    return req\n"
	pyB := "@route(\"/v2\")\ndef handle(req):\n    return req\n"
	outPyA := repomap.TagsFromBytes(t.Context(), "api.py", []byte(pyA))
	outPyB := repomap.TagsFromBytes(t.Context(), "api.py", []byte(pyB))
	if ch := repomap.DiffCallables("python", outPyA.Callables, outPyB.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableSignatureChanged {
		t.Fatalf("python decorator edit = %+v, want signature_changed", ch)
	}

	// Declarations with no callable body (interface/prototype) are excluded.
	tsNoBody := "export declare function externalFn(x: number): void;\n"
	outNoBody := repomap.TagsFromBytes(t.Context(), "defs.ts", []byte(tsNoBody))
	if len(outNoBody.Callables) != 0 {
		t.Fatalf("bodyless declaration should be excluded from callables: %+v", outNoBody.Callables)
	}
}

func TestA4SchemeCallPrecisionAndRecursion(t *testing.T) {
	src := strings.Join([]string{
		"(define (run a)",
		"  (helper a)",
		"  (run a))",
		"(quote (helper 1))",
		"'(helper 2)",
		"`(helper 3 ,(live 4))",
		"(let ((x (init_let 1))) (use_let x))",
		"(let* ((y (init_star 2))) (use_star y))",
		"(letrec ((z (init_rec 3))) (use_rec z))",
		"(let loop ((n (init_named 4))) (loop n))",
	}, "\n") + "\n"

	out := repomap.TagsFromBytes(t.Context(), "precision.scm", []byte(src))
	if out.Language != "scheme" || out.Failure != nil {
		t.Fatalf("scheme parse = lang:%q failure:%v", out.Language, out.Failure)
	}
	type wantCall struct {
		name string
		line int
	}
	var got []wantCall
	for _, c := range out.Calls {
		got = append(got, wantCall{name: c.Name, line: c.Line})
	}
	want := []wantCall{
		{name: "helper", line: 2},
		{name: "run", line: 3},
		{name: "live", line: 6},
		{name: "init_let", line: 7},
		{name: "use_let", line: 7},
		{name: "init_star", line: 8},
		{name: "use_star", line: 8},
		{name: "init_rec", line: 9},
		{name: "use_rec", line: 9},
		{name: "init_named", line: 10},
		{name: "loop", line: 10},
	}
	if len(got) != len(want) {
		t.Fatalf("scheme calls = %+v, want exact %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("scheme calls[%d] = %+v, want %+v (all=%+v)", i, got[i], want[i], got)
		}
	}

	// Verify callable attribution for Scheme: comment-only -> none,
	// body change -> body_changed, param change -> signature_changed.
	commentOnly := strings.Replace(src, "  (helper a)", "  ; comment\n  (helper a)", 1)
	bodyEdited := strings.Replace(src, "  (helper a)", "  (helper 99)", 1)
	sigEdited := strings.Replace(src, "(define (run a)", "(define (run a b)", 1)

	outComment := repomap.TagsFromBytes(t.Context(), "precision.scm", []byte(commentOnly))
	outBody := repomap.TagsFromBytes(t.Context(), "precision.scm", []byte(bodyEdited))
	outSig := repomap.TagsFromBytes(t.Context(), "precision.scm", []byte(sigEdited))

	if ch := repomap.DiffCallables("scheme", out.Callables, outComment.Callables); len(ch) != 0 {
		t.Fatalf("scheme comment-only edit produced changes: %+v", ch)
	}
	if ch := repomap.DiffCallables("scheme", out.Callables, outBody.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableBodyChanged || ch[0].Name != "run" {
		t.Fatalf("scheme body edit = %+v, want body_changed run", ch)
	}
	if ch := repomap.DiffCallables("scheme", out.Callables, outSig.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableSignatureChanged || ch[0].Name != "run" {
		t.Fatalf("scheme signature edit = %+v, want signature_changed run", ch)
	}
}
