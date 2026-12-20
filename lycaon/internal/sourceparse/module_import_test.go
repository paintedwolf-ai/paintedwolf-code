package sourceparse

import (
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Every grammar the registry gives imports and calls declares, for each
// import form, a fixture or why its language lacks that form. A call
// through a fixture's form resolves to the provider's definition and a
// member the provider lacks stays unresolved; where the form binds nothing,
// neither call resolves and the registry names the form as unbound.
func TestImportFormsFollowTheRegistry(t *testing.T) {
	fixtures := map[[2]string]grammar.ImportForm{}
	for _, m := range grammar.ImportForms {
		key := [2]string{m.Lang, m.Form}
		if _, dup := fixtures[key]; dup || !slices.Contains(grammar.Forms, m.Form) {
			t.Fatalf("fixture %s/%s is duplicated or names no form", m.Lang, m.Form)
		}
		fixtures[key] = m
	}
	registry := managed(t, workspace{"a.py": "def f():\n    return 1\n"})
	const offered = "SELECT lang,support,reason FROM capabilities WHERE relation='imports' AND support<>'inapplicable' AND lang IN (SELECT lang FROM capabilities WHERE relation='calls' AND support<>'inapplicable') ORDER BY lang"
	langs := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(registry.query(t, offered, 0)), "\n") {
		fields := strings.SplitN(line, "|", 3)
		lang, support, reason := fields[0], fields[1], fields[2]
		langs[lang] = true
		var unbound []string
		for _, form := range grammar.Forms {
			m, has := fixtures[[2]string{lang, form}]
			_, none := grammar.NoImportForm[lang][form]
			if has == none {
				t.Errorf("%s needs exactly one of a %s import fixture or a reason its language has none", lang, form)
				continue
			}
			if has && !importBinds(t, m) {
				unbound = append(unbound, form)
			}
		}
		if len(unbound) > 0 && (support != "partial" || reason != graph.ImportReason(unbound)) {
			t.Errorf("%s binds no names through %v but the registry reports %s: %s", lang, unbound, support, reason)
		}
		if len(unbound) == 0 && strings.HasPrefix(reason, graph.ImportReason(nil)) {
			t.Errorf("%s binds every import form but the registry reports %s", lang, reason)
		}
	}
	for key := range fixtures {
		if !langs[key[0]] {
			t.Errorf("import fixture for %s, which the registry gives no imports and calls", key[0])
		}
	}
	for lang := range grammar.NoImportForm {
		if !langs[lang] {
			t.Errorf("import form reasons for %s, which the registry gives no imports and calls", lang)
		}
	}
}

// importBinds reports whether the call through the fixture's import form
// resolves to the provider's member while the missing member stays
// unresolved. A form that binds nothing leaves both calls unresolved; any
// other outcome fails.
func importBinds(t *testing.T, m grammar.ImportForm) bool {
	t.Helper()
	files := workspace{m.Provider: m.ProviderText, m.Caller: m.CallerText}
	requireWellFormed(t, files)
	r := files.inspect(t, graph.NewCacheWithBudget(nil), New())
	// A grammar may record more than one definition row for a name.
	defined, callers, named := map[any]bool{}, map[any]bool{}, map[any]bool{}
	for _, row := range r.Tables["definitions"] {
		switch {
		case row[1] == m.Member && row[4] == m.Provider:
			defined[row[0]] = true
		case (row[1] == "g" || row[1] == "h") && row[4] == m.Caller:
			callers[row[0]] = true
			named[row[1]] = true
		}
	}
	var resolved []any
	for _, row := range r.Tables["calls"] {
		if callers[row[6]] {
			resolved = append(resolved, row[7])
		}
	}
	for _, row := range r.Tables["diagnostics"] {
		if row[1] == "imports" && row[2] == "partial_provider" {
			t.Errorf("%s/%s: file-wide import gap emitted: %v", m.Lang, m.Form, row)
		}
	}
	unresolved := 0
	var reasons []string
	for _, row := range r.Tables["unresolved_calls"] {
		if callers[row[1]] {
			unresolved++
			reason, _ := row[6].(string)
			reasons = append(reasons, reason)
		}
	}
	switch {
	case len(defined) == 0 || len(named) != 2:
		t.Errorf("%s/%s: %s defined as %v, callers %v", m.Lang, m.Form, m.Member, defined, callers)
	case len(resolved) == 1 && defined[resolved[0]] && unresolved == 1:
		if reasons[0] == "" {
			t.Errorf("%s/%s: unresolved call missing typed reason", m.Lang, m.Form)
		}
		checkOutOfRootImport(t, m)
		return true
	case len(resolved) == 0 && unresolved == 2:
		return false
	default:
		t.Errorf("%s/%s: calls resolved to %v (%s is %v), %d unresolved", m.Lang, m.Form, resolved, m.Member, defined, unresolved)
	}
	return false
}

// A bound import whose provider is outside every attached root leaves every
// call through that import in unresolved_calls with a typed reason.
func checkOutOfRootImport(t *testing.T, m grammar.ImportForm) {
	t.Helper()
	files := workspace{m.Caller: m.CallerText}
	r := files.inspect(t, graph.NewCacheWithBudget(nil), New())
	callers := map[any]bool{}
	for _, row := range r.Tables["definitions"] {
		if (row[1] == "g" || row[1] == "h") && row[4] == m.Caller {
			callers[row[0]] = true
		}
	}
	for _, row := range r.Tables["calls"] {
		if callers[row[6]] {
			t.Errorf("%s/%s: out-of-root call unexpectedly resolved: %v", m.Lang, m.Form, row)
		}
	}
	unresolved := 0
	for _, row := range r.Tables["unresolved_calls"] {
		if callers[row[1]] {
			unresolved++
			if reason, _ := row[6].(string); reason == "" {
				t.Errorf("%s/%s: out-of-root unresolved call missing typed reason: %v", m.Lang, m.Form, row)
			}
		}
	}
	if unresolved != 2 {
		t.Errorf("%s/%s: out-of-root unresolved calls = %d, want 2", m.Lang, m.Form, unresolved)
	}
}

// JavaScript and TypeScript files share module names, so an omitted sibling
// could define the same module; the call must not resolve to the one left.
func TestOmittedSiblingModuleLeavesMemberCallsUnresolved(t *testing.T) {
	sibling := map[string]string{".js": ".ts", ".ts": ".js"}
	checked := 0
	for _, m := range grammar.ImportForms {
		if m.Form != "module" {
			continue
		}
		ext := path.Ext(m.Provider)
		other, shared := sibling[ext]
		if !shared || path.Ext(m.Caller) != ext {
			continue
		}
		t.Run(m.Lang, func(t *testing.T) {
			oversized := strings.Repeat(" ", graph.MaxFileBytes+1)
			w := workspace{m.Provider: m.ProviderText, m.Caller: m.CallerText, strings.TrimSuffix(m.Provider, ext) + other: oversized}
			r := w.inspect(t, graph.NewCacheWithBudget(nil), New())
			if len(r.Tables["calls"]) != 0 || len(r.Tables["unresolved_calls"]) != 2 {
				t.Fatalf("calls=%v unresolved=%v", r.Tables["calls"], r.Tables["unresolved_calls"])
			}
		})
		checked++
	}
	if checked == 0 {
		t.Fatal("no catalog entry shares a module namespace")
	}
}

func TestRustAndCairoLexicalModulePaths(t *testing.T) {
	cases := []grammar.ImportForm{
		{
			Lang: "rust", Form: "named", Provider: "sub/b.rs", ProviderText: "pub fn f() -> i32 { 1 }\n",
			Caller: "sub/m.rs", CallerText: "use super::b::f;\nuse super::b::missing;\nfn g() -> i32 { f() }\nfn h() -> i32 { missing() }\n", Member: "f",
		},
		{
			Lang: "rust", Form: "module", Provider: "sub/b.rs", ProviderText: "pub fn f() -> i32 { 1 }\n",
			Caller: "sub/m.rs", CallerText: "use super::b;\nfn g() -> i32 { b::f() }\nfn h() -> i32 { b::missing() }\n", Member: "f",
		},
		{
			Lang: "rust", Form: "named", Provider: "b.rs", ProviderText: "pub fn f() -> i32 { 1 }\n",
			Caller: "sub/m.rs", CallerText: "use crate::b::f;\nuse crate::b::missing;\nfn g() -> i32 { f() }\nfn h() -> i32 { missing() }\n", Member: "f",
		},
		{
			Lang: "cairo", Form: "named", Provider: "b.cairo", ProviderText: "pub fn f() -> felt252 { 1 }\n",
			Caller: "m.cairo", CallerText: "use crate::b::f;\nuse crate::b::missing;\nfn g() -> felt252 { f() }\nfn h() -> felt252 { missing() }\n", Member: "f",
		},
		{
			Lang: "cairo", Form: "module", Provider: "b.cairo", ProviderText: "pub fn f() -> felt252 { 1 }\n",
			Caller: "m.cairo", CallerText: "use crate::b;\nfn g() -> felt252 { b::f() }\nfn h() -> felt252 { b::missing() }\n", Member: "f",
		},
	}
	for _, m := range cases {
		t.Run(m.Lang+"/"+m.Form+"/"+m.Caller, func(t *testing.T) {
			if !importBinds(t, m) {
				t.Fatalf("%s/%s did not bind lexical module path", m.Lang, m.Form)
			}
		})
	}
}

func TestRenameThroughResolvedNamedImports(t *testing.T) {
	fixtures := []struct {
		lang, provider, providerText, caller, callerText string
	}{
		{"scala", "pkg/B.scala", "package pkg\nobject B { def f() = 1 }\n",
			"M.scala", "import pkg.B.{f}\nobject M { def g() = f() }\n"},
		{"groovy", "pkg/B.groovy", "package pkg\nclass B { static int f() { 1 } }\n",
			"M.groovy", "import static pkg.B.f\nclass M { static int g() { f() } }\n"},
		{"cpp", "b.cpp", "namespace B { int f() { return 1; } }\n",
			"m.cpp", "using B::f;\nint g() { return f(); }\n"},
		{"swift", "B/b.swift", "public func f() -> Int { 1 }\n",
			"m.swift", "import func B.f\nfunc g() -> Int { f() }\n"},
		{"julia", "b.jl", "module B\nf() = 1\nend\n",
			"m.jl", "using .B: f\ng() = f()\n"},
		{"perl", "B.pm", "package B;\nsub f { return 1; }\n",
			"m.pl", "use B qw(f);\nsub g { return f(); }\n"},
		{"scheme", "b.scm", "(define-library (b) (export f) (begin (define (f) 1)))\n",
			"m.scm", "(import (only (b) f))\n(define (g) (f))\n"},
		{"commonlisp", "b.lisp", "(defpackage :b (:export #:f))\n(in-package :b)\n(defun f () 1)\n",
			"m.lisp", "(defpackage :m (:import-from :b #:f))\n(in-package :m)\n(defun g () (f))\n"},
		{"solidity", "b.sol", "pragma solidity ^0.8.0;\nfunction f() pure returns (uint) { return 1; }\n",
			"m.sol", "pragma solidity ^0.8.0;\nimport {f} from \"./b.sol\";\ncontract M { function g() public pure returns (uint) { return f(); } }\n"},
		{"move", "b.move", "module 0x1::b { public fun f(): u64 { 1 } }\n",
			"m.move", "module 0x1::m { use 0x1::b::f; fun g(): u64 { f() } }\n"},
		{"hack", "b.hack", "<?hh\nnamespace B;\nfunction f(): int { return 1; }\n",
			"m.hack", "<?hh\nnamespace M;\nuse function B\\f;\nfunction g(): int { return f(); }\n"},
		{"rust", "b.rs", "pub fn f() -> i32 { 1 }\n",
			"m.rs", "use crate::b::f;\nfn g() -> i32 { f() }\n"},
	}
	for _, tc := range fixtures {
		t.Run(tc.lang, func(t *testing.T) {
			w := workspace{tc.provider: tc.providerText, tc.caller: tc.callerText}
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), w, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"calls", "imports"})
			testutil.FailErr(t, "load", err)
			var target string
			for _, d := range facts.Tables["definitions"] {
				if d[1] == "f" && d[4] == tc.provider {
					target = d[0].(string)
					break
				}
			}
			if target == "" {
				t.Fatalf("missing definition f in %s: %v", tc.provider, facts.Tables["definitions"])
			}
			req := relation.Intent{
				RootID: "fixture", SnapshotID: "view", OperationID: "rename", PlanID: "plan",
				Rename: &relation.Rename{DefinitionID: target, NewName: "fresh"},
			}
			plan, err := src.Preview(t.Context(), req)
			testutil.FailErr(t, "rename preview", err)
			if plan.Reason != "" || len(plan.Hunks) < 3 {
				t.Fatalf("rename failed: %+v diagnostics=%v unresolved=%v", plan, facts.Tables["diagnostics"], facts.Tables["unresolved_calls"])
			}
			byPath := map[string]int{}
			for _, h := range plan.Hunks {
				if h.Original != "f" || h.Replacement != "fresh" {
					t.Errorf("unexpected hunk: %+v", h)
				}
				byPath[h.Path]++
			}
			if byPath[tc.provider] < 1 || byPath[tc.caller] < 2 {
				t.Fatalf("expected edits in both provider and caller, got %v (%+v)", byPath, plan.Hunks)
			}
		})
	}
}
