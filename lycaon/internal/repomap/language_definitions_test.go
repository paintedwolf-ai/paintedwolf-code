package repomap_test

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/odvcencio/gotreesitter/grammars"
)

// languageFixture is one source file and a definition it must yield, with the
// 1-based inclusive lines the definition covers.
type languageFixture struct {
	lang, filename, src string
	name, kind          string
	first, last         int
}

// languageFixtures covers every supported language and the TSX dialect.
var languageFixtures = []languageFixture{
	{
		lang: "apex", filename: "Engine.cls",
		src:  "public class Engine {\n    public void run(Integer a) {\n        helper(a);\n    }\n}\n",
		name: "run", kind: "method", first: 2, last: 4,
	},
	{
		lang: "bash", filename: "run.sh",
		src:  "run() {\n  helper \"$1\"\n}\n",
		name: "run", kind: "function", first: 1, last: 3,
	},
	{
		lang: "c", filename: "engine.c",
		src:  "void run(int a) {\n    helper(a);\n    ctx.finish(a);\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "c_sharp", filename: "Engine.cs",
		src:  "class Engine {\n    void Run(int a) {\n        Helper(a);\n        svc.Finish(a);\n    }\n}\n",
		name: "Run", kind: "method", first: 2, last: 5,
	},
	{
		lang: "cairo", filename: "engine.cairo",
		src:  "fn run(a: felt252) {\n    helper(a);\n}\n",
		name: "run", kind: "function", first: 1, last: 3,
	},
	{
		lang: "circom", filename: "engine.circom",
		src:  "function run(x) {\n    return helper(x);\n}\n",
		name: "run", kind: "function", first: 1, last: 3,
	},
	{
		lang: "clojure", filename: "engine.clj",
		src:  "(defn run [a]\n  (helper a))\n",
		name: "run", kind: "function", first: 1, last: 2,
	},
	{
		lang: "commonlisp", filename: "engine.lisp",
		src:  "(defun run (a)\n  (helper a))\n",
		name: "run", kind: "function", first: 1, last: 2,
	},
	{
		lang: "cpp", filename: "engine.cpp",
		src:  "int run(int a) {\n    helper(a);\n    ns::finish(a);\n    return a;\n}\n",
		name: "run", kind: "function", first: 1, last: 5,
	},
	{
		lang: "dart", filename: "engine.dart",
		src:  "void run(int a) {\n  helper(a);\n  svc.finish(a);\n}\n",
		name: "run", kind: "function", first: 1, last: 1,
	},
	{
		lang: "dockerfile", filename: "Dockerfile",
		src:  "FROM alpine:3.20 AS build\nRUN apk add --no-cache \\\n    curl\n",
		name: "alpine", kind: "module", first: 1, last: 1,
	},
	{
		lang: "elixir", filename: "engine.ex",
		src:  "defmodule Engine do\n  def run(a) do\n    helper(a)\n    Mod.finish(a)\n  end\nend\n",
		name: "run", kind: "function", first: 2, last: 5,
	},
	{
		lang: "go", filename: "engine.go",
		src:  "package engine\n\nfunc Run(a int) {\n\thelper(a)\n\tsvc.Finish(a)\n}\n",
		name: "Run", kind: "function", first: 3, last: 6,
	},
	{
		lang: "groovy", filename: "build.gradle",
		src:  "def run(a) {\n  helper(a)\n  svc.finish(a)\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "hack", filename: "engine.hack",
		src:  "<?hh\nfunction run(int $a): void {\n  helper($a);\n  $svc->finish($a);\n}\n",
		name: "run", kind: "function", first: 2, last: 5,
	},
	{
		lang: "hcl", filename: "main.tf",
		src:  "resource \"aws_s3_bucket\" \"logs\" {\n  bucket = \"my-logs\"\n  acl    = \"private\"\n}\n",
		name: "resource", kind: "section", first: 1, last: 4,
	},
	{
		lang: "html", filename: "index.html",
		src:  "<html>\n<body>\n<h1>Title</h1>\n<script>\nfunction run() {\n  helper(1);\n}\n</script>\n</body>\n</html>\n",
		name: "h1", kind: "section", first: 3, last: 3,
	},
	{
		lang: "java", filename: "Engine.java",
		src:  "class Engine {\n    void run(int a) {\n        helper(a);\n        svc.finish(a);\n    }\n}\n",
		name: "run", kind: "method", first: 2, last: 5,
	},
	{
		lang: "javascript", filename: "engine.mjs",
		src:  "function run(a) {\n  helper(a);\n  svc.finish(a);\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "json", filename: "config.json",
		src:  "{\n  \"server\": {\n    \"host\": \"localhost\",\n    \"port\": 8080\n  }\n}\n",
		name: "host", kind: "field", first: 3, last: 3,
	},
	{
		lang: "jsonnet", filename: "engine.libsonnet",
		src:  "local run(a) =\n  helper(a) + 1;\n{\n  out: run(1),\n}\n",
		name: "run", kind: "function", first: 1, last: 2,
	},
	{
		lang: "julia", filename: "engine.jl",
		src:  "function run(a)\n  helper(a)\n  Mod.finish(a)\nend\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "kotlin", filename: "engine.kts",
		src:  "fun run(a: Int) {\n    helper(a)\n    svc.finish(a)\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "lua", filename: "engine.lua",
		src:  "function run(a)\n  helper(a)\n  svc:finish(a)\nend\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "move", filename: "engine.move",
		src:  "module 0x1::engine {\n    public fun run(a: u64) {\n        helper(a);\n    }\n}\n",
		name: "run", kind: "function", first: 2, last: 4,
	},
	{
		lang: "ocaml", filename: "engine.ml",
		src:  "let run a =\n  helper a\n",
		name: "run", kind: "function", first: 1, last: 2,
	},
	{
		lang: "perl", filename: "engine.pl",
		src:  "sub run {\n  helper($a);\n  $svc->finish($a);\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "php", filename: "engine.php",
		src:  "<?php\nfunction run($a) {\n  helper($a);\n  $svc->finish($a);\n}\n",
		name: "run", kind: "function", first: 2, last: 5,
	},
	{
		lang: "powershell", filename: "engine.ps1",
		src:  "function Invoke-Run($a) {\n  Invoke-Helper 1\n  $svc.Finish(2)\n}\n",
		name: "Invoke-Run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "promql", filename: "alerts.promql",
		src:  "sum(\n  rate(http_requests_total[5m])\n)\n",
		name: "http_requests_total", kind: "field", first: 2, last: 2,
	},
	{
		lang: "proto", filename: "api.proto",
		src:  "syntax = \"proto3\";\nmessage Engine {\n  string id = 1;\n}\n",
		name: "Engine", kind: "type", first: 2, last: 4,
	},
	{
		lang: "python", filename: "engine.py",
		src:  "def run(a):\n    helper(a)\n    svc.finish(a)\n",
		name: "run", kind: "function", first: 1, last: 3,
	},
	{
		lang: "ql", filename: "engine.ql",
		src:  "predicate run(int x) {\n  helper(x)\n}\n",
		name: "run", kind: "function", first: 1, last: 3,
	},
	{
		lang: "r", filename: "engine.R",
		src:  "run <- function(a) {\n  helper(a)\n  pkg::finish(a)\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "ruby", filename: "engine.rb",
		src:  "def run(a)\n  helper(a)\n  svc.finish(a)\nend\n",
		name: "run", kind: "method", first: 1, last: 4,
	},
	{
		lang: "rust", filename: "engine.rs",
		src:  "fn run(a: i32) {\n    helper(a);\n    svc.finish(a);\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "scala", filename: "Engine.scala",
		src:  "object Engine {\n  def run(a: Int) = {\n    helper(a)\n    svc.finish(a)\n  }\n}\n",
		name: "run", kind: "function", first: 2, last: 5,
	},
	{
		lang: "scheme", filename: "engine.scm",
		src:  "(define (run a)\n  (helper a))\n",
		name: "run", kind: "function", first: 1, last: 2,
	},
	{
		lang: "solidity", filename: "Engine.sol",
		src:  "contract Engine {\n  function run(uint a) public {\n    helper(a);\n    svc.finish(a);\n  }\n}\n",
		name: "run", kind: "function", first: 2, last: 5,
	},
	{
		lang: "swift", filename: "Engine.swift",
		src:  "func run(_ a: Int) {\n    helper(a)\n    svc.finish(a)\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "typescript", filename: "engine.ts",
		src:  "export function run(a: number): void {\n  helper(a);\n  svc.finish(a);\n}\n",
		name: "run", kind: "function", first: 1, last: 4,
	},
	{
		lang: "tsx", filename: "Widget.tsx",
		src:  "export function Widget() {\n  helper(1);\n  return <div />;\n}\n",
		name: "Widget", kind: "function", first: 1, last: 4,
	},
	{
		lang: "vue", filename: "App.vue",
		src:  "<template>\n  <div>hello</div>\n</template>\n<script lang=\"ts\">\nfunction run() {\n  helper(1);\n}\n</script>\n",
		name: "template", kind: "tag", first: 1, last: 1,
	},
	{
		lang: "xml", filename: "config.xml",
		src:  "<root>\n  <item id=\"1\">\n    <name>wolf</name>\n  </item>\n</root>\n",
		name: "root", kind: "tag", first: 1, last: 5,
	},
	{
		lang: "yaml", filename: "config.yml",
		src:  "server:\n  host: localhost\n  port: 8080\n",
		name: "host", kind: "field", first: 2, last: 2,
	},
}

func TestLanguageFixturesCoverSupportedLanguages(t *testing.T) {
	want := append(slices.Clone(filekind.SupportedLanguages()), "tsx")
	var got []string
	for _, fx := range languageFixtures {
		got = append(got, fx.lang)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Fatalf("fixture languages %v, supported %v", got, want)
	}
}

// Every file form a language is registered for yields the same definition.
func TestEveryLanguageFormFindsItsDefinition(t *testing.T) {
	for _, fx := range languageFixtures {
		forms := registeredFileForms(fx.lang)
		if len(forms) == 0 {
			t.Fatalf("no registered file forms for %q", fx.lang)
		}
		if !slices.Contains(forms, fx.filename) {
			forms = append(forms, fx.filename)
		}
		for _, form := range forms {
			t.Run(fx.lang+"/"+form, func(t *testing.T) { requireDefinition(t, form, fx) })
		}
	}
	t.Run("jsx element", func(t *testing.T) {
		requireDefinition(t, "Card.jsx", languageFixture{
			lang: "javascript", src: "export function Card(x) {\n  helper(x);\n  return <div>{x}</div>;\n}\n",
			name: "Card", kind: "function", first: 1, last: 4,
		})
	})
}

// A form of a Lisp defines the name behind its keyword, whatever its body says.
func TestLispFormsDefineOneName(t *testing.T) {
	for filename, src := range map[string]string{
		"a.bass":  "(defn run [body] body)\n(def value body)\n",
		"a.clj":   "(defn ^:private run \"doc\" [body] body)\n(def value body)\n",
		"a.janet": "(defn run [body] body)\n(def value body)\n",
		"a.lisp":  "(defun run (body) body)\n",
		"a.rkt":   "#lang racket\n(define (run body) body)\n(define value body)\n",
		"a.scm":   "(define (run body) body)\n(define value body)\n",
		"a.yuck":  "(defwidget run [body] body)\n(defvar value body)\n",
	} {
		t.Run(filename, func(t *testing.T) {
			var got []string
			for _, tag := range repomap.SourceTags(t.Context(), filename, []byte(src)).Definitions {
				got = append(got, tag.Name)
			}
			want := []string{"run"}
			if strings.Contains(src, "value") {
				want = append(want, "value")
			}
			if !slices.Equal(got, want) {
				t.Errorf("defines %q, want %q", got, want)
			}
		})
	}
}

func requireDefinition(t *testing.T, filename string, fx languageFixture) {
	t.Helper()
	detected := filekind.Detect(t.Context(), filekind.DetectReq{Filename: filename, HeadSample: []byte(fx.src), Mode: filekind.DepthShallow})
	if detected.Grammar == nil || detected.Grammar.Name != fx.lang {
		t.Fatalf("Detect(%q) = %+v, want %q", filename, detected.Grammar, fx.lang)
	}
	out := repomap.SourceTags(t.Context(), filename, []byte(fx.src))
	if out.Language != fx.lang || out.Failure != nil {
		t.Fatalf("language %q, want %q (skip=%+v failure=%v)", out.Language, fx.lang, out.Skip, out.Failure)
	}
	for _, d := range out.Definitions {
		first := 1 + strings.Count(fx.src[:d.StartByte], "\n")
		last := first + strings.Count(strings.TrimSuffix(fx.src[d.StartByte:d.EndByte], "\n"), "\n")
		if d.Name == fx.name && d.Kind == fx.kind && first == fx.first && last == fx.last {
			if d.StartRow != first-1 {
				t.Fatalf("start row %d disagrees with byte %d on line %d", d.StartRow, d.StartByte, first)
			}
			return
		}
	}
	t.Fatalf("no %s %q on lines %d-%d in %+v", fx.kind, fx.name, fx.first, fx.last, out.Definitions)
}

func registeredFileForms(lang string) []string {
	norm := strings.ToLower(strings.TrimSpace(lang))
	if norm == "" {
		return nil
	}
	entry := grammars.DetectLanguageByName(norm)
	if entry == nil {
		return nil
	}
	seen := make(map[string]struct{})
	addIfWinner := func(sample string) {
		winner := filekind.GrammarForPath(sample)
		if winner == nil || !strings.EqualFold(winner.Name, entry.Name) {
			return
		}
		if _, dup := seen[sample]; dup {
			return
		}
		seen[sample] = struct{}{}
	}
	for _, ext := range entry.Extensions {
		e := strings.TrimSpace(ext)
		if e == "" {
			continue
		}
		if !strings.HasPrefix(e, ".") {
			addIfWinner(e)
		} else {
			addIfWinner("sample" + e)
		}
	}
	switch norm {
	case "dockerfile":
		addIfWinner("Dockerfile")
	case "groovy":
		addIfWinner("build.gradle")
	case "javascript":
		addIfWinner("sample.jsx")
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}
