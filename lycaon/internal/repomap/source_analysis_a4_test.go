package repomap_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/odvcencio/gotreesitter/grammars"
)

type wantCallRef struct {
	name string
	line int
}

type a4LanguageFixture struct {
	lang              string
	filename          string
	src               string
	wantUnitName      string
	wantUnitKind      string
	wantUnitNameLine  int
	wantUnitFirst     int
	wantUnitLast      int
	wantCalls         []wantCallRef
	callOnlySrc       string
	callOnlyWant      wantCallRef
	lookalikeSrc      string
	lookalikeName     string
	wantCallableName  string
	wantCallableFirst int
	wantCallableLast  int
	bodyEditFrom      string
	bodyEditTo        string
	sigEditFrom       string
	sigEditTo         string
}

// a4LanguageFixtures binds every language in filekind.SupportedLanguages()
// (exact set equality) plus the tsx dialect to real production detection
// with exact unit, call-line, and callable-attribution assertions.
var a4LanguageFixtures = []a4LanguageFixture{
	{
		lang: "apex", filename: "Engine.cls",
		src:          "public class Engine {\n    public void run(Integer a) {\n        helper(a);\n    }\n}\n",
		wantUnitName: "run", wantUnitKind: "method", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 3}},
		callOnlySrc:      "public class Caller {\n    { helper(1); }\n}\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 2},
		lookalikeSrc:     "public class Look {\n    // helper(1)\n    String s = 'helper(1)';\n}\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 2, wantCallableLast: 4,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(Integer a)", sigEditTo: "run(Integer a, Integer b)",
	},
	{
		lang: "bash", filename: "run.sh",
		src:          "run() {\n  helper \"$1\"\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 3,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "helper 42\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "# helper 42\necho \"helper 42\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 3,
		bodyEditFrom: "helper \"$1\"", bodyEditTo: "helper \"$2\"",
		sigEditFrom: "run()", sigEditTo: "function run()",
	},
	{
		lang: "c", filename: "engine.c",
		src:          "void run(int a) {\n    helper(a);\n    ctx.finish(a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "int x = helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "/* helper(1) */\nconst char *s = \"helper(1)\";\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(int a)", sigEditTo: "run(int a, int b)",
	},
	{
		lang: "c_sharp", filename: "Engine.cs",
		src:          "class Engine {\n    void Run(int a) {\n        Helper(a);\n        svc.Finish(a);\n    }\n}\n",
		wantUnitName: "Run", wantUnitKind: "method", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 5,
		wantCalls:        []wantCallRef{{name: "Helper", line: 3}, {name: "Finish", line: 4}},
		callOnlySrc:      "var x = Helper(1);\n",
		callOnlyWant:     wantCallRef{name: "Helper", line: 1},
		lookalikeSrc:     "// Helper(1)\nstring s = \"Helper(1)\";\n",
		lookalikeName:    "Helper",
		wantCallableName: "Run", wantCallableFirst: 2, wantCallableLast: 5,
		bodyEditFrom: "Helper(a);", bodyEditTo: "Helper(a + 1);",
		sigEditFrom: "Run(int a)", sigEditTo: "Run(int a, int b)",
	},
	{
		lang: "cairo", filename: "engine.cairo",
		src:          "fn run(a: felt252) {\n    helper(a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 3,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "const X: felt252 = helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nconst S: felt252 = 'helper';\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 3,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(a: felt252)", sigEditTo: "run(a: felt252, b: felt252)",
	},
	{
		lang: "circom", filename: "engine.circom",
		src:          "function run(x) {\n    return helper(x);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 3,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "component main = helper();\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nvar y = 1;\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 3,
		bodyEditFrom: "helper(x);", bodyEditTo: "helper(x + 1);",
		sigEditFrom: "run(x)", sigEditTo: "run(x, y)",
	},
	{
		lang: "clojure", filename: "engine.clj",
		src:          "(defn run [a]\n  (helper a))\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 2,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "(helper 1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "; (helper 1)\n\"(helper 1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 2,
		bodyEditFrom: "(helper a)", bodyEditTo: "(helper 2)",
		sigEditFrom: "[a]", sigEditTo: "[a b]",
	},
	{
		lang: "commonlisp", filename: "engine.lisp",
		src:          "(defun run (a)\n  (helper a))\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 2,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "(helper 1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "; (helper 1)\n\"(helper 1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 2,
		bodyEditFrom: "(helper a)", bodyEditTo: "(helper 2)",
		sigEditFrom: "(a)", sigEditTo: "(a b)",
	},
	{
		lang: "cpp", filename: "engine.cpp",
		src:          "int run(int a) {\n    helper(a);\n    ns::finish(a);\n    return a;\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 5,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "int x = helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nconst char* s = \"helper(1)\";\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 5,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(int a)", sigEditTo: "run(int a, int b)",
	},
	{
		lang: "dart", filename: "engine.dart",
		src:          "void run(int a) {\n  helper(a);\n  svc.finish(a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 1,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "final x = helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nfinal s = 'helper(1)';\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(int a)", sigEditTo: "run(int a, int b)",
	},
	{
		lang: "dockerfile", filename: "Dockerfile",
		src:          "FROM alpine:3.20 AS build\nRUN apk add --no-cache \\\n    curl\n",
		wantUnitName: "alpine", wantUnitKind: "module", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 1,
	},
	{
		lang: "elixir", filename: "engine.ex",
		src:          "defmodule Engine do\n  def run(a) do\n    helper(a)\n    Mod.finish(a)\n  end\nend\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 5,
		wantCalls:        []wantCallRef{{name: "helper", line: 3}, {name: "finish", line: 4}},
		callOnlySrc:      "helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "# helper(1)\n\"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 2, wantCallableLast: 5,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "def run(a)", sigEditTo: "def run(a, b)",
	},
	{
		lang: "go", filename: "engine.go",
		src:          "package engine\n\nfunc Run(a int) {\n\thelper(a)\n\tsvc.Finish(a)\n}\n",
		wantUnitName: "Run", wantUnitKind: "function", wantUnitNameLine: 3, wantUnitFirst: 3, wantUnitLast: 6,
		wantCalls:        []wantCallRef{{name: "helper", line: 4}, {name: "Finish", line: 5}},
		callOnlySrc:      "package engine\n\nvar _ = helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 3},
		lookalikeSrc:     "package engine\n\n// helper(1)\nvar s = \"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "Run", wantCallableFirst: 3, wantCallableLast: 6,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "Run(a int)", sigEditTo: "Run(a int, b int)",
	},
	{
		lang: "groovy", filename: "build.gradle",
		src:          "def run(a) {\n  helper(a)\n  svc.finish(a)\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\ndef s = \"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "run(a)", sigEditTo: "run(a, b)",
	},
	{
		lang: "hack", filename: "engine.hack",
		src:          "<?hh\nfunction run(int $a): void {\n  helper($a);\n  $svc->finish($a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 5,
		wantCalls:        []wantCallRef{{name: "helper", line: 3}, {name: "finish", line: 4}},
		callOnlySrc:      "<?hh\nhelper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 2},
		lookalikeSrc:     "<?hh\n// helper(1)\n$s = 'helper(1)';\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 2, wantCallableLast: 5,
		bodyEditFrom: "helper($a);", bodyEditTo: "helper($a + 1);",
		sigEditFrom: "run(int $a)", sigEditTo: "run(int $a, int $b)",
	},
	{
		lang: "hcl", filename: "main.tf",
		src:          "resource \"aws_s3_bucket\" \"logs\" {\n  bucket = \"my-logs\"\n  acl    = \"private\"\n}\n",
		wantUnitName: "resource", wantUnitKind: "section", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
	},
	{
		lang: "html", filename: "index.html",
		src:          "<html>\n<body>\n<h1>Title</h1>\n<script>\nfunction run() {\n  helper(1);\n}\n</script>\n</body>\n</html>\n",
		wantUnitName: "h1", wantUnitKind: "section", wantUnitNameLine: 3, wantUnitFirst: 3, wantUnitLast: 3,
	},
	{
		lang: "java", filename: "Engine.java",
		src:          "class Engine {\n    void run(int a) {\n        helper(a);\n        svc.finish(a);\n    }\n}\n",
		wantUnitName: "run", wantUnitKind: "method", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 5,
		wantCalls:        []wantCallRef{{name: "helper", line: 3}, {name: "finish", line: 4}},
		callOnlySrc:      "class Caller {\n    int x = helper(1);\n}\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 2},
		lookalikeSrc:     "class Look {\n    // helper(1)\n    String s = \"helper(1)\";\n}\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 2, wantCallableLast: 5,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(int a)", sigEditTo: "run(int a, int b)",
	},
	{
		lang: "javascript", filename: "engine.mjs",
		src:          "function run(a) {\n  helper(a);\n  svc.finish(a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nconst s = 'helper(1)';\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(a)", sigEditTo: "run(a, b)",
	},
	{
		lang: "json", filename: "config.json",
		src:          "{\n  \"server\": {\n    \"host\": \"localhost\",\n    \"port\": 8080\n  }\n}\n",
		wantUnitName: "server.host", wantUnitKind: "field", wantUnitNameLine: 3, wantUnitFirst: 3, wantUnitLast: 3,
	},
	{
		lang: "jsonnet", filename: "engine.libsonnet",
		src:          "local run(a) =\n  helper(a) + 1;\n{\n  out: run(1),\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 2,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "run", line: 4}},
		callOnlySrc:      "helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\n\"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 2,
		bodyEditFrom: "helper(a) + 1", bodyEditTo: "helper(a) + 2",
		sigEditFrom: "run(a)", sigEditTo: "run(a, b)",
	},
	{
		lang: "julia", filename: "engine.jl",
		src:          "function run(a)\n  helper(a)\n  Mod.finish(a)\nend\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "# helper(1)\ns = \"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "run(a)", sigEditTo: "run(a, b)",
	},
	{
		lang: "kotlin", filename: "engine.kts",
		src:          "fun run(a: Int) {\n    helper(a)\n    svc.finish(a)\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "val x = helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nval s = \"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "run(a: Int)", sigEditTo: "run(a: Int, b: Int)",
	},
	{
		lang: "lua", filename: "engine.lua",
		src:          "function run(a)\n  helper(a)\n  svc:finish(a)\nend\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "-- helper(1)\nlocal s = \"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "run(a)", sigEditTo: "run(a, b)",
	},
	{
		lang: "move", filename: "engine.move",
		src:          "module 0x1::engine {\n    public fun run(a: u64) {\n        helper(a);\n    }\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 3}},
		callOnlySrc:      "module 0x1::caller {\n    const X: u64 = helper(1);\n}\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 2},
		lookalikeSrc:     "module 0x1::look {\n    // helper(1)\n    const X: u64 = 1;\n}\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 2, wantCallableLast: 4,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(a: u64)", sigEditTo: "run(a: u64, b: u64)",
	},
	{
		lang: "ocaml", filename: "engine.ml",
		src:          "let run a =\n  helper a\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 2,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "let _ = helper 1\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "(* helper 1 *)\nlet _ = \"helper 1\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 2,
		bodyEditFrom: "helper a", bodyEditTo: "helper 2",
		sigEditFrom: "let run a =", sigEditTo: "let run a b =",
	},
	{
		lang: "perl", filename: "engine.pl",
		src:          "sub run {\n  helper($a);\n  $svc->finish($a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "# helper(1)\nmy $s = 'helper(1)';\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper($a);", bodyEditTo: "helper($b);",
		sigEditFrom: "sub run {", sigEditTo: "sub run ($) {",
	},
	{
		lang: "php", filename: "engine.php",
		src:          "<?php\nfunction run($a) {\n  helper($a);\n  $svc->finish($a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 5,
		wantCalls:        []wantCallRef{{name: "helper", line: 3}, {name: "finish", line: 4}},
		callOnlySrc:      "<?php\nhelper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 2},
		lookalikeSrc:     "<?php\n// helper(1)\n$s = 'helper(1)';\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 2, wantCallableLast: 5,
		bodyEditFrom: "helper($a);", bodyEditTo: "helper($a + 1);",
		sigEditFrom: "run($a)", sigEditTo: "run($a, $b)",
	},
	{
		lang: "powershell", filename: "engine.ps1",
		src:          "function Invoke-Run($a) {\n  Invoke-Helper 1\n  $svc.Finish(2)\n}\n",
		wantUnitName: "Invoke-Run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "Invoke-Helper", line: 2}, {name: "Finish", line: 3}},
		callOnlySrc:      "Invoke-Helper 1\n",
		callOnlyWant:     wantCallRef{name: "Invoke-Helper", line: 1},
		lookalikeSrc:     "# Invoke-Helper 1\n$s = 'Invoke-Helper 1'\n",
		lookalikeName:    "Invoke-Helper",
		wantCallableName: "Invoke-Run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "Invoke-Helper 1", bodyEditTo: "Invoke-Helper 2",
		sigEditFrom: "Invoke-Run($a)", sigEditTo: "Invoke-Run($a, $b)",
	},
	{
		lang: "promql", filename: "alerts.promql",
		src:          "sum(\n  rate(http_requests_total[5m])\n)\n",
		wantUnitName: "http_requests_total", wantUnitKind: "field", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 2,
	},
	{
		lang: "proto", filename: "api.proto",
		src:          "syntax = \"proto3\";\nmessage Engine {\n  string id = 1;\n}\n",
		wantUnitName: "Engine", wantUnitKind: "type", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 4,
	},
	{
		lang: "python", filename: "engine.py",
		src:          "def run(a):\n    helper(a)\n    svc.finish(a)\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 3,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "# helper(1)\ns = 'helper(1)'\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 3,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "run(a)", sigEditTo: "run(a, b)",
	},
	{
		lang: "ql", filename: "engine.ql",
		src:          "predicate run(int x) {\n  helper(x)\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 3,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "from int x where helper(x) select x\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(x)\nfrom string s where s = \"helper(x)\" select s\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 3,
		bodyEditFrom: "helper(x)", bodyEditTo: "helper(x + 1)",
		sigEditFrom: "run(int x)", sigEditTo: "run(int x, int y)",
	},
	{
		lang: "r", filename: "engine.R",
		src:          "run <- function(a) {\n  helper(a)\n  pkg::finish(a)\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "# helper(1)\ns <- \"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "function(a)", sigEditTo: "function(a, b)",
	},
	{
		lang: "ruby", filename: "engine.rb",
		src:          "def run(a)\n  helper(a)\n  svc.finish(a)\nend\n",
		wantUnitName: "run", wantUnitKind: "method", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "# helper(1)\ns = 'helper(1)'\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "run(a)", sigEditTo: "run(a, b)",
	},
	{
		lang: "rust", filename: "engine.rs",
		src:          "fn run(a: i32) {\n    helper(a);\n    svc.finish(a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "const X: i32 = helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nconst S: &str = \"helper(1)\";\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(a: i32)", sigEditTo: "run(a: i32, b: i32)",
	},
	{
		lang: "scala", filename: "Engine.scala",
		src:          "object Engine {\n  def run(a: Int) = {\n    helper(a)\n    svc.finish(a)\n  }\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 5,
		wantCalls:        []wantCallRef{{name: "helper", line: 3}, {name: "finish", line: 4}},
		callOnlySrc:      "val x = helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nval s = \"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 2, wantCallableLast: 5,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "run(a: Int)", sigEditTo: "run(a: Int, b: Int)",
	},
	{
		lang: "scheme", filename: "engine.scm",
		src:          "(define (run a)\n  (helper a))\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 2,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "(helper 1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "; (helper 1)\n\"(helper 1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 2,
		bodyEditFrom: "(helper a)", bodyEditTo: "(helper 2)",
		sigEditFrom: "(run a)", sigEditTo: "(run a b)",
	},
	{
		lang: "solidity", filename: "Engine.sol",
		src:          "contract Engine {\n  function run(uint a) public {\n    helper(a);\n    svc.finish(a);\n  }\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 5,
		wantCalls:        []wantCallRef{{name: "helper", line: 3}, {name: "finish", line: 4}},
		callOnlySrc:      "contract Caller {\n  uint x = helper(1);\n}\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 2},
		lookalikeSrc:     "contract Look {\n  // helper(1)\n  string s = \"helper(1)\";\n}\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 2, wantCallableLast: 5,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(uint a)", sigEditTo: "run(uint a, uint b)",
	},
	{
		lang: "swift", filename: "Engine.swift",
		src:          "func run(_ a: Int) {\n    helper(a)\n    svc.finish(a)\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "let x = helper(1)\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nlet s = \"helper(1)\"\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a)", bodyEditTo: "helper(a + 1)",
		sigEditFrom: "run(_ a: Int)", sigEditTo: "run(_ a: Int, _ b: Int)",
	},
	{
		lang: "typescript", filename: "engine.ts",
		src:          "export function run(a: number): void {\n  helper(a);\n  svc.finish(a);\n}\n",
		wantUnitName: "run", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}, {name: "finish", line: 3}},
		callOnlySrc:      "helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nconst s: string = 'helper(1)';\n",
		lookalikeName:    "helper",
		wantCallableName: "run", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(a);", bodyEditTo: "helper(a + 1);",
		sigEditFrom: "run(a: number)", sigEditTo: "run(a: number, b: number)",
	},
	{
		lang: "tsx", filename: "Widget.tsx",
		src:          "export function Widget() {\n  helper(1);\n  return <div />;\n}\n",
		wantUnitName: "Widget", wantUnitKind: "function", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 4,
		wantCalls:        []wantCallRef{{name: "helper", line: 2}},
		callOnlySrc:      "helper(1);\n",
		callOnlyWant:     wantCallRef{name: "helper", line: 1},
		lookalikeSrc:     "// helper(1)\nconst s = 'helper(1)';\n",
		lookalikeName:    "helper",
		wantCallableName: "Widget", wantCallableFirst: 1, wantCallableLast: 4,
		bodyEditFrom: "helper(1);", bodyEditTo: "helper(2);",
		sigEditFrom: "Widget()", sigEditTo: "Widget(props: any)",
	},
	{
		lang: "vue", filename: "App.vue",
		src:          "<template>\n  <div>hello</div>\n</template>\n<script lang=\"ts\">\nfunction run() {\n  helper(1);\n}\n</script>\n",
		wantUnitName: "template", wantUnitKind: "tag", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 1,
	},
	{
		lang: "xml", filename: "config.xml",
		src:          "<root>\n  <item id=\"1\">\n    <name>wolf</name>\n  </item>\n</root>\n",
		wantUnitName: "root", wantUnitKind: "tag", wantUnitNameLine: 1, wantUnitFirst: 1, wantUnitLast: 5,
	},
	{
		lang: "yaml", filename: "config.yml",
		src:          "server:\n  host: localhost\n  port: 8080\n",
		wantUnitName: "server.host", wantUnitKind: "field", wantUnitNameLine: 2, wantUnitFirst: 2, wantUnitLast: 2,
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

			// Verify at least one multiline structural unit plus exact named unit
			// coordinates (name, kind, name_line, inclusive first/last lines).
			hasMultiline := false
			matchedNamed := false
			for _, u := range out.Units {
				if u.FirstLine < 1 || u.LastLine < u.FirstLine {
					t.Fatalf("invalid unit line span: %+v", u)
				}
				if u.LastLine > u.FirstLine {
					hasMultiline = true
				}
				if u.Named && u.Name == fx.wantUnitName && u.Kind == fx.wantUnitKind &&
					u.NameLine == fx.wantUnitNameLine && u.FirstLine == fx.wantUnitFirst && u.LastLine == fx.wantUnitLast {
					matchedNamed = true
				}
			}
			if !hasMultiline {
				t.Errorf("expected at least one multiline structural unit for %s, got %+v", fx.lang, out.Units)
			}
			if !matchedNamed {
				t.Errorf("expected exact unit (%s %q nameLine=%d lines=%d-%d) for %s, got %+v",
					fx.wantUnitKind, fx.wantUnitName, fx.wantUnitNameLine, fx.wantUnitFirst, fx.wantUnitLast, fx.lang, out.Units)
			}

			if filekind.IsCallableLanguage(fx.lang) {
				// Assert every expected direct and member/qualified call at its exact 1-based line.
				for _, wc := range fx.wantCalls {
					if !hasCallAtLine(out.Calls, fx.lang, wc.name, wc.line) {
						t.Errorf("expected call %q at line %d in %s, got %+v", wc.name, wc.line, fx.lang, out.Calls)
					}
				}
				// Verify call-only file retains @reference.call at exact line before early return.
				callOnly := repomap.TagsFromBytes(t.Context(), fx.filename, []byte(fx.callOnlySrc))
				if !hasCallAtLine(callOnly.Calls, fx.lang, fx.callOnlyWant.name, fx.callOnlyWant.line) {
					t.Errorf("call-only file for %s lost call %q@%d: calls=%+v skip=%+v",
						fx.lang, fx.callOnlyWant.name, fx.callOnlyWant.line, callOnly.Calls, callOnly.Skip)
				}
				// Verify comments/strings do not produce false @reference.call captures.
				look := repomap.TagsFromBytes(t.Context(), fx.filename, []byte(fx.lookalikeSrc))
				if hasCallNamed(look.Calls, fx.lang, fx.lookalikeName) {
					t.Errorf("lookalike comment/string for %s produced false call %q: %+v", fx.lang, fx.lookalikeName, look.Calls)
				}
				// Verify exact callable bounds and header vs body change attribution.
				matchedCallable := false
				for _, c := range out.Callables {
					if c.Name == fx.wantCallableName && c.FirstLine == fx.wantCallableFirst && c.LastLine == fx.wantCallableLast {
						matchedCallable = true
					}
				}
				if !matchedCallable {
					t.Errorf("expected callable %q at lines %d-%d for %s, got %+v",
						fx.wantCallableName, fx.wantCallableFirst, fx.wantCallableLast, fx.lang, out.Callables)
				}
				bodyEditedSrc := strings.Replace(fx.src, fx.bodyEditFrom, fx.bodyEditTo, 1)
				if bodyEditedSrc == fx.src {
					t.Fatalf("bodyEditFrom %q did not match fixture for %s", fx.bodyEditFrom, fx.lang)
				}
				outBody := repomap.TagsFromBytes(t.Context(), fx.filename, []byte(bodyEditedSrc))
				if ch := repomap.DiffCallables(fx.lang, out.Callables, outBody.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableBodyChanged || ch[0].Name != fx.wantCallableName {
					t.Errorf("%s body edit diff = %+v, want single body_changed %q", fx.lang, ch, fx.wantCallableName)
				}
				sigEditedSrc := strings.Replace(fx.src, fx.sigEditFrom, fx.sigEditTo, 1)
				if sigEditedSrc == fx.src {
					t.Fatalf("sigEditFrom %q did not match fixture for %s", fx.sigEditFrom, fx.lang)
				}
				outSig := repomap.TagsFromBytes(t.Context(), fx.filename, []byte(sigEditedSrc))
				if ch := repomap.DiffCallables(fx.lang, out.Callables, outSig.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableSignatureChanged || ch[0].Name != fx.wantCallableName {
					t.Errorf("%s sig edit diff = %+v, want single signature_changed %q", fx.lang, ch, fx.wantCallableName)
				}
			} else if fx.lang != "html" && fx.lang != "vue" && len(out.Calls) > 0 {
				// Declarative formats (excluding embedded script blocks in HTML/Vue) must not invent call rows.
				t.Errorf("declarative format %s produced unexpected calls: %+v", fx.lang, out.Calls)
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

func hasCallAtLine(calls []repomap.CallReference, lang, want string, line int) bool {
	for _, c := range calls {
		if filekind.SameIdentifier(lang, c.Name, lang, want) && c.Line == line {
			return true
		}
	}
	return false
}

func assertFixtureExtraction(t *testing.T, filename string, fx a4LanguageFixture) {
	t.Helper()
	out := repomap.TagsFromBytes(t.Context(), filename, []byte(fx.src))
	if out.Language != fx.lang {
		t.Fatalf("%s: detected language = %q, want %q (skip=%+v failure=%v)", filename, out.Language, fx.lang, out.Skip, out.Failure)
	}
	if out.Failure != nil {
		t.Fatalf("%s: unexpected parse failure: %v", filename, out.Failure)
	}
	hasMultiline := false
	matchedNamed := false
	for _, u := range out.Units {
		if u.FirstLine < 1 || u.LastLine < u.FirstLine {
			t.Fatalf("%s: invalid unit line span: %+v", filename, u)
		}
		if u.LastLine > u.FirstLine {
			hasMultiline = true
		}
		if u.Named && u.Name == fx.wantUnitName && u.Kind == fx.wantUnitKind &&
			u.NameLine == fx.wantUnitNameLine && u.FirstLine == fx.wantUnitFirst && u.LastLine == fx.wantUnitLast {
			matchedNamed = true
		}
	}
	if !hasMultiline {
		t.Errorf("%s: expected at least one multiline structural unit for %s, got %+v", filename, fx.lang, out.Units)
	}
	if !matchedNamed {
		t.Errorf("%s: expected exact unit (%s %q nameLine=%d lines=%d-%d) for %s, got %+v",
			filename, fx.wantUnitKind, fx.wantUnitName, fx.wantUnitNameLine, fx.wantUnitFirst, fx.wantUnitLast, fx.lang, out.Units)
	}
	if filekind.IsCallableLanguage(fx.lang) {
		for _, wc := range fx.wantCalls {
			if !hasCallAtLine(out.Calls, fx.lang, wc.name, wc.line) {
				t.Errorf("%s: expected call %q at line %d in %s, got %+v", filename, wc.name, wc.line, fx.lang, out.Calls)
			}
		}
		matchedCallable := false
		for _, c := range out.Callables {
			if c.Name == fx.wantCallableName && c.FirstLine == fx.wantCallableFirst && c.LastLine == fx.wantCallableLast {
				matchedCallable = true
			}
		}
		if !matchedCallable {
			t.Errorf("%s: expected callable %q at lines %d-%d for %s, got %+v",
				filename, fx.wantCallableName, fx.wantCallableFirst, fx.wantCallableLast, fx.lang, out.Callables)
		}
	} else if fx.lang != "html" && fx.lang != "vue" && len(out.Calls) > 0 {
		t.Errorf("%s: declarative format %s produced unexpected calls: %+v", filename, fx.lang, out.Calls)
	}
}

func TestA4ProductionAliasesAndSpecialFilenames(t *testing.T) {
	// Dynamically expand every supported language fixture across all effective
	// file forms registered in filekind (including .gradle fallback and .jsx),
	// asserting exact extraction facts rather than only language detection.
	for _, fx := range a4LanguageFixtures {
		forms := registeredFileForms(fx.lang)
		if len(forms) == 0 {
			t.Fatalf("no effective registered file forms for %q", fx.lang)
		}
		for _, form := range forms {
			t.Run(fx.lang+"/"+form, func(t *testing.T) {
				det := filekind.Detect(t.Context(), filekind.DetectReq{
					Filename: form, HeadSample: []byte(fx.src), Mode: filekind.DepthShallow,
				})
				if det.Grammar == nil || det.Grammar.Name != fx.lang {
					t.Fatalf("Detect(%q) = %+v, want %q", form, det.Grammar, fx.lang)
				}
				assertFixtureExtraction(t, form, fx)
			})
		}
	}

	// Cover JSX syntax explicitly through actual production detection.
	t.Run("jsx_component", func(t *testing.T) {
		jsxSrc := "export function Card(x) {\n  helper(x);\n  return <div>{x}</div>;\n}\n"
		det := filekind.Detect(t.Context(), filekind.DetectReq{
			Filename: "Card.jsx", HeadSample: []byte(jsxSrc), Mode: filekind.DepthShallow,
		})
		if det.Grammar == nil || (det.Grammar.Name != "javascript" && det.Grammar.Name != "jsx") {
			t.Fatalf("Detect(Card.jsx) = %+v, want javascript/jsx", det.Grammar)
		}
		out := repomap.TagsFromBytes(t.Context(), "Card.jsx", []byte(jsxSrc))
		if out.Failure != nil || !hasCallAtLine(out.Calls, out.Language, "helper", 2) {
			t.Fatalf("Card.jsx extraction failed: lang=%q calls=%+v failure=%v", out.Language, out.Calls, out.Failure)
		}
		if len(out.Callables) != 1 || out.Callables[0].Name != "Card" || out.Callables[0].FirstLine != 1 || out.Callables[0].LastLine != 4 {
			t.Fatalf("Card.jsx callables = %+v, want Card at 1-4", out.Callables)
		}
	})
}

func TestA4DartSiblingCallableBoundaries(t *testing.T) {
	baseSrc := strings.Join([]string{
		"void first(int a) {",  // 1
		"  helper(a);",         // 2
		"}",                    // 3
		"void second(int b) {", // 4
		"  other(b);",          // 5
		"}",                    // 6
		"abstract class Box {", // 7
		"  void noBody();",     // 8 (bodyless: must be excluded)
		"  int alpha(int x) {", // 9
		"    return x + 1;",    // 10
		"  }",                  // 11
		"  int beta(int y) =>", // 12
		"    y + 2;",           // 13
		"}",                    // 14
	}, "\n") + "\n"

	base := repomap.TagsFromBytes(t.Context(), "siblings.dart", []byte(baseSrc))
	byKey := map[string]repomap.CallableFact{}
	for _, f := range base.Callables {
		byKey[f.Scope+"."+f.Name] = f
	}
	if _, hasBodyless := byKey["Box.noBody"]; hasBodyless {
		t.Fatalf("bodyless Dart method must be excluded: %+v", base.Callables)
	}
	wantSpans := map[string][2]int{
		".first":    {1, 3},
		".second":   {4, 6},
		"Box.alpha": {9, 11},
		"Box.beta":  {12, 13},
	}
	for key, want := range wantSpans {
		f, ok := byKey[key]
		if !ok || f.FirstLine != want[0] || f.LastLine != want[1] {
			t.Fatalf("Dart callable %q = %+v, want lines %d-%d", key, f, want[0], want[1])
		}
	}

	// Edit strictly inside second's body: first's header and body MUST remain unchanged.
	editedTop := strings.Replace(baseSrc, "other(b);", "other(b + 1);", 1)
	afterTop := repomap.TagsFromBytes(t.Context(), "siblings.dart", []byte(editedTop))
	chTop := repomap.DiffCallables("dart", base.Callables, afterTop.Callables)
	if len(chTop) != 1 || chTop[0].Kind != repomap.CallableBodyChanged || chTop[0].Name != "second" {
		t.Fatalf("top-level sibling body edit = %+v, want single body_changed second", chTop)
	}

	// Edit strictly inside Box.beta's expression body: Box.alpha MUST remain unchanged.
	editedMethod := strings.Replace(baseSrc, "y + 2;", "y + 3;", 1)
	afterMethod := repomap.TagsFromBytes(t.Context(), "siblings.dart", []byte(editedMethod))
	chMethod := repomap.DiffCallables("dart", base.Callables, afterMethod.Callables)
	if len(chMethod) != 1 || chMethod[0].Kind != repomap.CallableBodyChanged || chMethod[0].Name != "beta" || chMethod[0].Scope != "Box" {
		t.Fatalf("class sibling body edit = %+v, want single body_changed Box.beta", chMethod)
	}
}

func TestA4NamedArrowExpressionBodies(t *testing.T) {
	cases := []struct {
		lang     string
		filename string
		base     string
		bodyEdit string
		sigEdit  string
		comment  string
	}{
		{
			lang: "javascript", filename: "arrow.js",
			base:     "const compute = (x) =>\n  x + 1;\n",
			bodyEdit: "const compute = (x) =>\n  x + 2;\n",
			sigEdit:  "const compute = (x, y) =>\n  x + 1;\n",
			comment:  "// doc\nconst compute = (x) =>\n  /* note */ x + 1;\n",
		},
		{
			lang: "typescript", filename: "arrow.ts",
			base:     "export const compute = (x: number): number =>\n  x + 1;\n",
			bodyEdit: "export const compute = (x: number): number =>\n  x + 2;\n",
			sigEdit:  "export const compute = (x: number, y: number): number =>\n  x + 1;\n",
			comment:  "// doc\nexport const compute = (x: number): number =>\n  /* note */ x + 1;\n",
		},
		{
			lang: "tsx", filename: "Arrow.tsx",
			base:     "export const compute = (x: number) =>\n  <span>{x + 1}</span>;\n",
			bodyEdit: "export const compute = (x: number) =>\n  <span>{x + 2}</span>;\n",
			sigEdit:  "export const compute = (x: number, y: number) =>\n  <span>{x + 1}</span>;\n",
			comment:  "// doc\nexport const compute = (x: number) =>\n  <span>{x + 1}</span>;\n",
		},
		{
			lang: "python", filename: "lam.py",
			base:     "compute = lambda x: x + 1\n",
			bodyEdit: "compute = lambda x: x + 2\n",
			sigEdit:  "compute = lambda x, y: x + 1\n",
			comment:  "# doc\ncompute = lambda x: x + 1\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			outBase := repomap.TagsFromBytes(t.Context(), tc.filename, []byte(tc.base))
			if len(outBase.Callables) != 1 || outBase.Callables[0].Name != "compute" {
				t.Fatalf("%s base callables = %+v, want single compute", tc.lang, outBase.Callables)
			}
			// TS/TSX published outline tag stays constant (unchanged outline identity).
			if tc.lang == "typescript" || tc.lang == "tsx" {
				if len(outBase.Tags) != 1 || outBase.Tags[0].Kind != "constant" || outBase.Tags[0].Name != "compute" {
					t.Fatalf("%s published tags changed: %+v", tc.lang, outBase.Tags)
				}
			}
			outComment := repomap.TagsFromBytes(t.Context(), tc.filename, []byte(tc.comment))
			if ch := repomap.DiffCallables(tc.lang, outBase.Callables, outComment.Callables); len(ch) != 0 {
				t.Fatalf("%s comment-only edit produced changes: %+v", tc.lang, ch)
			}
			outBody := repomap.TagsFromBytes(t.Context(), tc.filename, []byte(tc.bodyEdit))
			if ch := repomap.DiffCallables(tc.lang, outBase.Callables, outBody.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableBodyChanged {
				t.Fatalf("%s body edit = %+v, want body_changed", tc.lang, ch)
			}
			outSig := repomap.TagsFromBytes(t.Context(), tc.filename, []byte(tc.sigEdit))
			if ch := repomap.DiffCallables(tc.lang, outBase.Callables, outSig.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableSignatureChanged {
				t.Fatalf("%s sig edit = %+v, want signature_changed", tc.lang, ch)
			}
		})
	}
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

func TestEmbeddedScriptLangAttributeUsesASTNotSubstrings(t *testing.T) {
	// Spaced `lang = "ts"` must be recognized as TypeScript (TS type alias + typed function).
	spacedTS := `<template><div/></template>
<script lang = "ts">
type UserId = string;
function computeScore(id: UserId): number {
  return id.length;
}
</script>
`
	outSpaced := repomap.TagsFromBytes(t.Context(), "Comp.vue", []byte(spacedTS))
	foundType := false
	foundFunc := false
	for _, u := range outSpaced.StructuralUnits {
		if u.Name == "UserId" {
			foundType = true
		}
		if u.Name == "computeScore" {
			foundFunc = true
		}
	}
	for _, c := range outSpaced.Callables {
		if c.Name == "computeScore" {
			foundFunc = true
		}
	}
	if !foundType || !foundFunc {
		t.Fatalf("spaced lang = \"ts\" should parse as TypeScript; units=%+v callables=%+v", outSpaced.StructuralUnits, outSpaced.Callables)
	}

	// `data-lang="ts"` must NOT match `lang="ts"`; it must remain JavaScript (so TS `type UserId = string` is not parsed as a TS type unit).
	dataLang := `<template><div/></template>
<script data-lang="ts">
type UserId = string;
function plainJs(x) {
  return x + 1;
}
</script>
`
	outDataLang := repomap.TagsFromBytes(t.Context(), "Comp.vue", []byte(dataLang))
	for _, u := range outDataLang.StructuralUnits {
		if u.Name == "UserId" {
			t.Fatalf("data-lang=\"ts\" was misclassified as TypeScript; units=%+v", outDataLang.StructuralUnits)
		}
	}
}

func TestSignificantCompilerDirectivesAreNotDiscardedAsInertComments(t *testing.T) {
	// A regular comment inside a Go function body produces zero diff, whereas
	// adding a significant //go: directive inside the callable is NOT discarded.
	baseGo := "package p\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	inertCommentGo := "package p\n\nfunc Compute(x int) int {\n\t// ordinary note\n\treturn x + 1\n}\n"
	directiveGo := "package p\n\nfunc Compute(x int) int {\n\t//go:directive\n\treturn x + 1\n}\n"

	base := repomap.TagsFromBytes(t.Context(), "p.go", []byte(baseGo))
	inert := repomap.TagsFromBytes(t.Context(), "p.go", []byte(inertCommentGo))
	directive := repomap.TagsFromBytes(t.Context(), "p.go", []byte(directiveGo))

	if ch := repomap.DiffCallables("go", base.Callables, inert.Callables); len(ch) != 0 {
		t.Fatalf("inert comment edit produced changes: %+v", ch)
	}
	if ch := repomap.DiffCallables("go", base.Callables, directive.Callables); len(ch) != 1 || ch[0].Kind != repomap.CallableBodyChanged {
		t.Fatalf("significant //go: directive edit was discarded as inert comment; got changes=%+v, want body_changed", ch)
	}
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
