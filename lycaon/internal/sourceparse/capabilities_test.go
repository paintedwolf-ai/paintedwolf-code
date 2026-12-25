package sourceparse

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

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
	"tsx":        {"a.tsx", "function old(){return <i/>} function other(){return <b/>} function run(){return <p>{old()}</p>}"},
	"typescript": {"a.ts", "function old():number{return 1} function other():number{return 2} function run():number{return old()}"},
	"xml":        {"a.xml", `<a xmlns:old="urn:a" xmlns:other="urn:b"><old:x/></a>`},
	"proto":      {"a.proto", `syntax="proto3"; message old {} message other {} message Run { old item = 1; }`},
	"html":       {"a.html", `<label for="old">Name</label><input id="old"><input id="other">`},
	"hcl":        {"a.tf", "locals {\n old = 1\n other = 2\n}\noutput \"value\" { value = local.old }\n"},
	"json":       {"a.json", `{"old":1,"other":2}`},
	"dockerfile": {"Dockerfile", "FROM alpine AS old\nFROM alpine AS other\nCOPY --from=old /a /b\n"},
	"yaml":       {"a.yaml", "a: &old 1\nb: *old\nc: &other 2\n"},
}

func TestExecutableEditObligations(t *testing.T) {
	ctx, parses := countParses(t.Context())
	s := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), workspace{}, New(), nil)
	defer s.Close()
	capabilities, err := s.EditCapabilities(ctx)
	testutil.FailErr(t, "edit capabilities", err)
	missing := map[string]bool{}
	for _, lang := range filekind.SupportedLanguages() {
		if _, ok := editable[lang]; !ok && lang != "promql" {
			t.Errorf("no independently selected edit obligation for %s", lang)
		}
	}
	for _, lang := range filekind.SupportedLanguages() {
		for _, op := range []string{"rename", "references", "retarget"} {
			missing[lang+"/"+op] = true
		}
	}
	for _, row := range capabilities {
		lang, op := row[0].(string), row[2].(string)
		name := lang + "/" + op
		if !missing[name] || row[1] == "" || row[4] == "" {
			t.Fatalf("unaccounted capability %v", row)
		}
		delete(missing, name)
		tc, known := editable[lang]
		applies := row[3] == "partial" || row[3] == "supported"
		document := slices.Contains([]string{"yaml", "html", "hcl", "json", "dockerfile", "proto", "xml"}, lang)
		expected := known && !(document && op == "retarget") && !(lang == "json" && op == "references")
		if applies != expected {
			t.Errorf("unevidenced or missing implementation: %+v", row)
		}
		if !applies {
			continue
		}
		t.Run(name, func(t *testing.T) {
			defer func() {
				if !t.Failed() {
					return
				}
				syn, err := New().Parse(t.Context(), graph.File{Path: tc.path, Lang: lang}, []byte(tc.source))
				var details strings.Builder
				for _, n := range syn.Nodes {
					details.WriteString(n.Field + "=" + n.Kind + " ")
				}
				t.Logf("selection projection: %v malformed=%t %s", err, syn.Malformed, details.String())
			}()
			w := workspace{tc.path: tc.source}
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"calls"})
			testutil.FailErr(t, "load selections", err)
			defs := map[any]string{}
			for _, d := range facts.Tables["definitions"] {
				defs[d[1]] = d[0].(string)
			}
			req := relation.Intent{RootID: "fixture", SnapshotID: "view", OperationID: "operation", PlanID: "plan"}
			var want []int
			replacement := "fresh"
			if op == "retarget" {
				replacement = "other"
				if len(facts.Tables["calls"]) != 1 {
					t.Fatalf("no unique call: %v", facts.Tables["calls"])
				}
				req.Retarget = []relation.Retarget{{SiteID: facts.Tables["calls"][0][5].(string), ExpectedCalleeID: defs["old"], ReplacementID: defs["other"]}}
				want = []int{strings.LastIndex(tc.source, "old")}
			} else {
				req.Rename = &relation.Rename{DefinitionID: defs["old"], NewName: "fresh"}
				want = []int{strings.Index(tc.source, "old")}
				if lang != "json" {
					want = append(want, strings.LastIndex(tc.source, "old"))
				}
			}
			plan, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "preview", err)
			if len(plan.Hunks) != len(want) || plan.Reason != "" {
				t.Fatalf("unsafe or missing edits: %+v defs=%v diagnostics=%v", plan, defs, facts.Tables["diagnostics"])
			}
			for i, h := range plan.Hunks {
				if h.Path != tc.path || h.Start != want[i] || h.Original != "old" || h.Replacement != replacement {
					t.Errorf("wrong edit %v", h)
				}
			}
			checkSQLSelection(t, w, op, document, plan.Hunks)
			if op == "rename" {
				updated := applyHunks(t, tc.source, plan.Hunks)
				verifyReloadedTargetIdentity(t, tc.path, updated, replacement, "other", document, len(want)-1)
				bad := req
				bad.Rename = &relation.Rename{DefinitionID: defs["old"], NewName: "1bad"}
				invalid, err := src.Preview(t.Context(), bad)
				testutil.FailErr(t, "invalid identifier rename", err)
				if invalid.Reason != "unsafe_rename" || len(invalid.Hunks) != 0 {
					t.Fatalf("accepted invalid identifier rename: %+v", invalid)
				}
			}
			stale := req
			stale.SnapshotID = "prior"
			refused, err := src.Preview(t.Context(), stale)
			testutil.FailErr(t, "stale selection", err)
			if refused.Reason != "stale_snapshot" || len(refused.Hunks) != 0 {
				t.Fatalf("accepted stale selection: %+v", refused)
			}
			if op == "retarget" {
				req.Retarget[0].ExpectedCalleeID = defs["other"]
			} else {
				req.Rename.NewName = "other"
			}
			rejected, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "preview conflict", err)
			if rejected.Reason == "" || len(rejected.Hunks) > 0 || w[tc.path] != tc.source {
				t.Fatalf("unsafe proposal %+v", rejected)
			}
		})
	}
	if len(missing) > 0 || parses.Load() != 0 {
		t.Fatalf("missing=%v parses=%d", missing, parses.Load())
	}
}

func TestRenameRefusesUnownedReferences(t *testing.T) {
	for _, tc := range []struct{ name, path, source, next string }{
		{"function value", "a.py", "def old(): return 1\ncallback=old\n", "fresh"},
		{"reserved word", "a.py", "def old(): return 1\n", "class"},
		{"generated file", "a.py", "# @generated\ndef old(): return 1\n", "fresh"},
		{"visibility change", "a.go", "package a\nfunc old() int{return 1}\n", "Exported"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := workspace{tc.path: tc.source}
			s := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer s.Close()
			snap, err := s.Load(t.Context(), []string{"definitions"})
			testutil.FailErr(t, "source definitions", err)
			var target string
			for _, d := range snap.Tables["definitions"] {
				if d[1] == "old" {
					target = d[0].(string)
				}
			}
			plan, err := s.Preview(t.Context(), relation.Intent{RootID: "fixture", SnapshotID: "view", PlanID: "id", OperationID: "op", Rename: &relation.Rename{DefinitionID: target, NewName: tc.next}})
			testutil.FailErr(t, "preview invalid rename", err)
			if target == "" || plan.Reason == "" || len(plan.Hunks) > 0 {
				t.Errorf("unsafe rename: %+v %+v", tc, plan)
			}
		})
	}
}

func TestClosedPrivateBindingAgainstOtherWork(t *testing.T) {
	const preamble = `import java.util.List;

class Pricing {
    // An unrelated unresolved library does not read our private method.
    int size(List<String> items) { return items.size(); }

    private static int subtotal(int units) { return units * 10; }
    int invoice(int units) { return subtotal(units); }
`
	for _, tc := range []struct {
		name, extra string
		safe        bool
	}{
		{"ordinary code", "", true},
		{"reference", "java.util.function.IntUnaryOperator map = Pricing::subtotal;", false},
		{"shadow", "int run(int subtotal) { return subtotal; }", false},
		{"overload", "private static int subtotal() { return 10; }", false},
		{"reflective lookup", `void run() { Pricing.class.getDeclaredMethod("subtotal"); }`, false},
		{"incomplete method", "int run( { return 0; }", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := workspace{"Pricing.java": preamble + tc.extra + "\n}\n"}
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"definitions"})
			testutil.FailErr(t, "definitions", err)
			var target string
			for _, def := range facts.Tables["definitions"] {
				if def[1] == "subtotal" {
					target = def[0].(string)
					break
				}
			}
			req := relation.Intent{RootID: "fixture", SnapshotID: "view", OperationID: "rename", PlanID: "review", Rename: &relation.Rename{DefinitionID: target, NewName: "itemTotal"}}
			plan, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "private selection", err)
			if tc.safe {
				if len(plan.Hunks) != 2 || plan.Hunks[0].Start != strings.Index(preamble, "subtotal") || plan.Hunks[1].Start != strings.LastIndex(preamble, "subtotal") {
					t.Fatalf("missed verified private references: %+v", plan)
				}
			} else if plan.Reason == "" || len(plan.Hunks) != 0 {
				t.Fatalf("unproven operation: %+v", plan)
			}
		})
	}
}
