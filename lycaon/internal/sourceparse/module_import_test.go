package sourceparse

import (
	"maps"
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

// importBinds reports whether the call in g through the fixture's import form
// resolves to the provider's member while the missing member in h stays
// unresolved with a typed reason. A form that binds nothing leaves both calls
// unresolved; any other outcome fails.
func importBinds(t *testing.T, m grammar.ImportForm) bool {
	t.Helper()
	files := workspace{m.Provider: m.ProviderText, m.Caller: m.CallerText}
	requireWellFormed(t, files)
	r := files.inspect(t, graph.NewCacheWithBudget(nil), New())
	// A grammar may record more than one definition row for a name.
	defined, gIDs, hIDs := map[any]bool{}, map[any]bool{}, map[any]bool{}
	for _, row := range r.Tables["definitions"] {
		switch {
		case row[1] == m.Member && row[4] == m.Provider:
			defined[row[0]] = true
		case row[1] == "g" && row[4] == m.Caller:
			gIDs[row[0]] = true
		case row[1] == "h" && row[4] == m.Caller:
			hIDs[row[0]] = true
		}
	}
	if len(defined) == 0 || len(gIDs) == 0 || len(hIDs) == 0 {
		t.Errorf("%s/%s: %s defined as %v, g=%v h=%v", m.Lang, m.Form, m.Member, defined, gIDs, hIDs)
		return false
	}
	var gResolved, hResolved []any
	for _, row := range r.Tables["calls"] {
		switch {
		case gIDs[row[6]]:
			gResolved = append(gResolved, row[7])
		case hIDs[row[6]]:
			hResolved = append(hResolved, row[7])
		}
	}
	var gUnresolved, hUnresolved []string
	for _, row := range r.Tables["unresolved_calls"] {
		reason, _ := row[6].(string)
		switch {
		case gIDs[row[1]]:
			gUnresolved = append(gUnresolved, reason)
		case hIDs[row[1]]:
			hUnresolved = append(hUnresolved, reason)
		}
	}
	if len(hResolved) != 0 || len(hUnresolved) != 1 || hUnresolved[0] == "" {
		t.Errorf("%s/%s: missing call h resolved=%v unresolved=%v", m.Lang, m.Form, hResolved, hUnresolved)
		return false
	}
	switch {
	case len(gResolved) == 1 && defined[gResolved[0]] && len(gUnresolved) == 0:
		if !isBoundImportReason(hUnresolved[0]) {
			t.Errorf("%s/%s: missing call h reason=%q, want bound-import reason", m.Lang, m.Form, hUnresolved[0])
		}
		checkImportGaps(t, m, r, true)
		checkOutOfRootImport(t, m)
		return true
	case len(gResolved) == 0 && len(gUnresolved) == 1 && gUnresolved[0] != "":
		checkImportGaps(t, m, r, false)
		return false
	default:
		t.Errorf("%s/%s: g resolved=%v (%s is %v) unresolved=%v; h resolved=%v unresolved=%v", m.Lang, m.Form, gResolved, m.Member, defined, gUnresolved, hResolved, hUnresolved)
	}
	return false
}

// diagnostics columns are (reason, stage, relation, lang, path, line, col, id, detail).
// Compare each file's partial_provider gap count against a matched import-free
// baseline of the same caller so pre-existing provider limits are separated
// from gaps introduced by the import form — including an import that newly
// makes both calls and imports partial.
func checkImportGaps(t *testing.T, m grammar.ImportForm, r relation.Snapshot, bound bool) {
	t.Helper()
	baseCaller := stripImportFromCaller(m)
	baseFiles := workspace{m.Provider: m.ProviderText, m.Caller: baseCaller}
	requireWellFormed(t, baseFiles)
	base := baseFiles.inspect(t, graph.NewCacheWithBudget(nil), New())
	count := func(s relation.Snapshot, p, rel string) int {
		n := 0
		for _, row := range s.Tables["diagnostics"] {
			if row[0] == "partial_provider" && row[2] == rel && row[4] == p {
				n++
			}
		}
		return n
	}
	for _, p := range []string{m.Provider, m.Caller} {
		gotImp, baseImp := count(r, p, "imports"), count(base, p, "imports")
		if bound {
			if gotImp > baseImp {
				t.Errorf("%s/%s: %s added file-wide import gap (%d > baseline %d)", m.Lang, m.Form, p, gotImp, baseImp)
			}
			gotCalls, baseCalls := count(r, p, "calls"), count(base, p, "calls")
			if gotCalls > baseCalls {
				t.Errorf("%s/%s: %s added file-wide call gap (%d > baseline %d)", m.Lang, m.Form, p, gotCalls, baseCalls)
			}
		} else {
			// Unbound forms on specialized languages may disable directScope on
			// m.Caller, yielding at most one pre-existing enumerated partial_provider
			// row. Any count above max(baseImp, 1) on specialized — or above baseImp
			// on lexical (where enumerated imports is supported) — is an added gap.
			limit := baseImp
			if baseImp == 0 && !slices.Contains([]string{"c", "cairo", "go", "javascript", "python", "rust", "typescript"}, m.Lang) && p == m.Caller {
				limit = 1
			}
			if gotImp > limit {
				t.Errorf("%s/%s: %s added file-wide import gap (%d > baseline limit %d)", m.Lang, m.Form, p, gotImp, limit)
			}
		}
	}
}

func stripImportFromCaller(m grammar.ImportForm) string {
	text := m.CallerText
	switch m.Lang {
	case "clojure":
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			return "(ns m)\n" + rest
		}
	case "commonlisp":
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			return "(defpackage :m (:use :cl))\n" + rest
		}
	case "java":
		if idx := strings.Index(text, "class M"); idx >= 0 {
			return text[idx:]
		}
	case "php":
		if idx := strings.Index(text, "function g"); idx >= 0 {
			return "<?php namespace M; " + text[idx:]
		}
	case "move":
		if idx := strings.Index(text, "fun g"); idx >= 0 {
			return "module 0x1::m { " + text[idx:]
		}
	case "vue":
		if idx := strings.Index(text, "function g"); idx >= 0 {
			return "<template><b>x</b></template><script setup>\n" + text[idx:]
		}
	case "jsonnet":
		if _, rest, ok := strings.Cut(text, "\n"); ok {
			return rest
		}
	}
	var kept []string
	for _, line := range strings.Split(text, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "import ") || strings.HasPrefix(trim, "from ") ||
			strings.HasPrefix(trim, "use ") || strings.HasPrefix(trim, "using ") ||
			strings.HasPrefix(trim, "alias ") || strings.HasPrefix(trim, "namespace C =") ||
			strings.HasPrefix(trim, "include ") ||
			strings.HasPrefix(trim, "local b = require") || strings.HasPrefix(trim, "module C =") ||
			strings.HasPrefix(trim, "open ") || strings.HasPrefix(trim, "require_relative ") ||
			strings.HasPrefix(trim, "source(") || strings.HasPrefix(trim, "source ") ||
			strings.HasPrefix(trim, "(import ") || strings.HasPrefix(trim, ". ./") {
			continue
		}
		kept = append(kept, line)
	}
	return strings.Join(kept, "\n")
}

func isBoundImportReason(reason string) bool {
	return reason == "import_binding" || reason == "ambiguous_module" || reason == "ambiguous_import"
}

// A bound import whose provider is outside every attached root leaves both g
// and h in unresolved_calls with a bound-import typed reason.
func checkOutOfRootImport(t *testing.T, m grammar.ImportForm) {
	t.Helper()
	files := workspace{m.Caller: m.CallerText}
	r := files.inspect(t, graph.NewCacheWithBudget(nil), New())
	gIDs, hIDs := map[any]bool{}, map[any]bool{}
	for _, row := range r.Tables["definitions"] {
		switch {
		case row[1] == "g" && row[4] == m.Caller:
			gIDs[row[0]] = true
		case row[1] == "h" && row[4] == m.Caller:
			hIDs[row[0]] = true
		}
	}
	for _, row := range r.Tables["calls"] {
		if gIDs[row[6]] || hIDs[row[6]] {
			t.Errorf("%s/%s: out-of-root call unexpectedly resolved: %v", m.Lang, m.Form, row)
		}
	}
	var gReasons, hReasons []string
	for _, row := range r.Tables["unresolved_calls"] {
		reason, _ := row[6].(string)
		switch {
		case gIDs[row[1]]:
			gReasons = append(gReasons, reason)
		case hIDs[row[1]]:
			hReasons = append(hReasons, reason)
		}
	}
	if len(gReasons) != 1 || !isBoundImportReason(gReasons[0]) {
		t.Errorf("%s/%s: out-of-root g unresolved=%v, want 1 bound-import reason", m.Lang, m.Form, gReasons)
	}
	if len(hReasons) != 1 || !isBoundImportReason(hReasons[0]) {
		t.Errorf("%s/%s: out-of-root h unresolved=%v, want 1 bound-import reason", m.Lang, m.Form, hReasons)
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

type lexicalModulePathCase struct {
	name, lang, targetPath string
	files                  workspace
	expectResolved         bool
}

var rustCairoLexicalPathCases = []lexicalModulePathCase{
	{
		name: "rust/super-from-mod-rs", lang: "rust", targetPath: "src/b.rs", expectResolved: true,
		files: workspace{
			"src/lib.rs":     "mod b;\nmod sub;\n",
			"src/b.rs":       "pub fn f() -> i32 { 1 }\n",
			"b.rs":           "pub fn f() -> i32 { 2 }\n",
			"other/b.rs":     "pub fn f() -> i32 { 3 }\n",
			"src/sub/mod.rs": "use super::b::f;\nfn g() -> i32 { f() }\n",
		},
	},
	{
		name: "rust/crate-from-mod-rs", lang: "rust", targetPath: "src/b.rs", expectResolved: true,
		files: workspace{
			"src/lib.rs":     "mod b;\nmod sub;\n",
			"src/b.rs":       "pub fn f() -> i32 { 1 }\n",
			"b.rs":           "pub fn f() -> i32 { 2 }\n",
			"other/b.rs":     "pub fn f() -> i32 { 3 }\n",
			"src/sub/mod.rs": "use crate::b::f;\nfn g() -> i32 { f() }\n",
		},
	},
	{
		name: "rust/super-module-from-mod-rs", lang: "rust", targetPath: "src/b.rs", expectResolved: true,
		files: workspace{
			"src/lib.rs":     "mod b;\nmod sub;\n",
			"src/b.rs":       "pub fn f() -> i32 { 1 }\n",
			"b.rs":           "pub fn f() -> i32 { 2 }\n",
			"src/sub/mod.rs": "use super::b;\nfn g() -> i32 { b::f() }\n",
		},
	},
	{
		name: "rust/super-cannot-escape-crate-root", lang: "rust", targetPath: "src/b.rs", expectResolved: false,
		files: workspace{
			"src/lib.rs":     "mod b;\nmod sub;\n",
			"src/b.rs":       "pub fn f() -> i32 { 1 }\n",
			"b.rs":           "pub fn f() -> i32 { 2 }\n",
			"src/sub/mod.rs": "use super::super::b::f;\nfn g() -> i32 { f() }\n",
		},
	},
	{
		name: "cairo/super-from-mod-cairo", lang: "cairo", targetPath: "src/b.cairo", expectResolved: true,
		files: workspace{
			"src/lib.cairo":     "mod b;\nmod sub;\n",
			"src/b.cairo":       "pub fn f() -> felt252 { 1 }\n",
			"b.cairo":           "pub fn f() -> felt252 { 2 }\n",
			"src/sub/mod.cairo": "use super::b::f;\nfn g() -> felt252 { f() }\n",
		},
	},
	{
		name: "cairo/crate-from-mod-cairo", lang: "cairo", targetPath: "src/b.cairo", expectResolved: true,
		files: workspace{
			"src/lib.cairo":     "mod b;\nmod sub;\n",
			"src/b.cairo":       "pub fn f() -> felt252 { 1 }\n",
			"b.cairo":           "pub fn f() -> felt252 { 2 }\n",
			"src/sub/mod.cairo": "use crate::b::f;\nfn g() -> felt252 { f() }\n",
		},
	},
	{
		name: "cairo/super-module-from-mod-cairo", lang: "cairo", targetPath: "src/b.cairo", expectResolved: true,
		files: workspace{
			"src/lib.cairo":     "mod b;\nmod sub;\n",
			"src/b.cairo":       "pub fn f() -> felt252 { 1 }\n",
			"b.cairo":           "pub fn f() -> felt252 { 2 }\n",
			"src/sub/mod.cairo": "use super::b;\nfn g() -> felt252 { b::f() }\n",
		},
	},
	{
		name: "cairo/super-cannot-escape-crate-root", lang: "cairo", targetPath: "src/b.cairo", expectResolved: false,
		files: workspace{
			"src/lib.cairo":     "mod b;\nmod sub;\n",
			"src/b.cairo":       "pub fn f() -> felt252 { 1 }\n",
			"b.cairo":           "pub fn f() -> felt252 { 2 }\n",
			"src/sub/mod.cairo": "use super::super::b::f;\nfn g() -> felt252 { f() }\n",
		},
	},
	{
		name: "rust/inline-mod-in-src-lib-rs", lang: "rust", targetPath: "src/b.rs", expectResolved: true,
		files: workspace{
			"src/lib.rs":   "mod b;\nmod inner { use super::b::f; fn g() -> i32 { f() } }\n",
			"src/b.rs":     "pub fn f() -> i32 { 1 }\n",
			"b.rs":         "pub fn f() -> i32 { 2 }\n",
			"src/lib/b.rs": "pub fn f() -> i32 { 3 }\n",
		},
	},
	{
		name: "rust/inline-mod-in-src-main-rs", lang: "rust", targetPath: "src/b.rs", expectResolved: true,
		files: workspace{
			"src/main.rs":   "mod b;\nmod inner { use super::b::f; fn g() -> i32 { f() } }\n",
			"src/b.rs":      "pub fn f() -> i32 { 1 }\n",
			"b.rs":          "pub fn f() -> i32 { 2 }\n",
			"src/main/b.rs": "pub fn f() -> i32 { 3 }\n",
		},
	},
	{
		name: "rust/inline-mod-in-root-lib-rs", lang: "rust", targetPath: "b.rs", expectResolved: true,
		files: workspace{
			"lib.rs":   "mod b;\nmod inner { use super::b::f; fn g() -> i32 { f() } }\n",
			"b.rs":     "pub fn f() -> i32 { 1 }\n",
			"lib/b.rs": "pub fn f() -> i32 { 2 }\n",
		},
	},
	{
		name: "rust/inline-mod-in-src-lib-cannot-escape", lang: "rust", targetPath: "src/b.rs", expectResolved: false,
		files: workspace{
			"src/lib.rs": "mod b;\nmod inner { use super::super::b::f; fn g() -> i32 { f() } }\n",
			"src/b.rs":   "pub fn f() -> i32 { 1 }\n",
			"b.rs":       "pub fn f() -> i32 { 2 }\n",
		},
	},
	{
		name: "rust/top-level-super-in-src-lib-rejected", lang: "rust", targetPath: "src/b.rs", expectResolved: false,
		files: workspace{
			"src/lib.rs": "use super::b::f;\nfn g() -> i32 { f() }\n",
			"src/b.rs":   "pub fn f() -> i32 { 1 }\n",
			"b.rs":       "pub fn f() -> i32 { 2 }\n",
		},
	},
	{
		name: "cairo/inline-mod-in-src-lib-cairo", lang: "cairo", targetPath: "src/b.cairo", expectResolved: true,
		files: workspace{
			"src/lib.cairo":   "mod b;\nmod inner { use super::b::f; fn g() -> felt252 { f() } }\n",
			"src/b.cairo":     "pub fn f() -> felt252 { 1 }\n",
			"b.cairo":         "pub fn f() -> felt252 { 2 }\n",
			"src/lib/b.cairo": "pub fn f() -> felt252 { 3 }\n",
		},
	},
	{
		name: "cairo/inline-mod-in-src-lib-cannot-escape", lang: "cairo", targetPath: "src/b.cairo", expectResolved: false,
		files: workspace{
			"src/lib.cairo": "mod b;\nmod inner { use super::super::b::f; fn g() -> felt252 { f() } }\n",
			"src/b.cairo":   "pub fn f() -> felt252 { 1 }\n",
			"b.cairo":       "pub fn f() -> felt252 { 2 }\n",
		},
	},
}

func TestRustAndCairoLexicalModulePaths(t *testing.T) {
	// Verify crate:: and super:: from mod files and crate entry inline modules
	// resolve to the crate-local target, never to decoys outside the crate root.
	for _, tc := range rustCairoLexicalPathCases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.files.inspect(t, graph.NewCacheWithBudget(nil), New())
			var wantID, decoyID, gID any
			for _, row := range r.Tables["definitions"] {
				switch {
				case row[1] == "f" && row[4] == tc.targetPath:
					wantID = row[0]
				case row[1] == "f" && row[4] != tc.targetPath:
					decoyID = row[0]
				case row[1] == "g":
					gID = row[0]
				}
			}
			if wantID == nil || decoyID == nil || gID == nil {
				t.Fatalf("missing defs want=%v decoy=%v g=%v", wantID, decoyID, gID)
			}
			var calls []any
			for _, row := range r.Tables["calls"] {
				if row[6] == gID {
					calls = append(calls, row[7])
				}
			}
			if tc.expectResolved {
				if len(calls) != 1 || calls[0] != wantID {
					t.Fatalf("calls=%v want [%v] (decoy=%v)", calls, wantID, decoyID)
				}
			} else if len(calls) != 0 {
				t.Fatalf("escaped crate root: calls=%v (decoy=%v)", calls, decoyID)
			}
		})
	}

	// Renaming src/b.rs::f through crate:: and super:: (from both src/sub/mod.rs
	// and an inline module in src/lib.rs) must edit only src/b.rs and the caller,
	// never a same-named decoy outside the crate root.
	for _, rc := range []struct {
		name  string
		files workspace
	}{
		{
			name: "rust/rename-preserves-decoy/super-mod-rs",
			files: workspace{
				"src/lib.rs":     "mod b;\nmod sub;\n",
				"src/b.rs":       "pub fn f() -> i32 { 1 }\n",
				"other/b.rs":     "pub fn keep() -> i32 { 2 }\n",
				"src/sub/mod.rs": "use super::b::f;\nfn g() -> i32 { f() }\n",
			},
		},
		{
			name: "rust/rename-preserves-decoy/crate-mod-rs",
			files: workspace{
				"src/lib.rs":     "mod b;\nmod sub;\n",
				"src/b.rs":       "pub fn f() -> i32 { 1 }\n",
				"other/b.rs":     "pub fn keep() -> i32 { 2 }\n",
				"src/sub/mod.rs": "use crate::b::f;\nfn g() -> i32 { f() }\n",
			},
		},
		{
			name: "rust/rename-preserves-decoy/inline-src-lib-rs",
			files: workspace{
				"src/lib.rs": "mod b;\nmod inner { use super::b::f; fn g() -> i32 { f() } }\n",
				"src/b.rs":   "pub fn f() -> i32 { 1 }\n",
				"other/b.rs": "pub fn keep() -> i32 { 2 }\n",
			},
		},
	} {
		t.Run(rc.name, func(t *testing.T) {
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), rc.files, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"calls", "imports"})
			testutil.FailErr(t, "load", err)
			var target string
			for _, d := range facts.Tables["definitions"] {
				if d[1] == "f" && d[4] == "src/b.rs" {
					target = d[0].(string)
				}
			}
			plan, err := src.Preview(t.Context(), relation.Intent{
				RootID: "fixture", SnapshotID: "view", OperationID: "rename", PlanID: "plan",
				Rename: &relation.Rename{DefinitionID: target, NewName: "fresh"},
			})
			testutil.FailErr(t, "preview", err)
			if plan.Reason != "" || len(plan.Hunks) != 3 {
				t.Fatalf("unexpected plan: %+v", plan)
			}
			for _, h := range plan.Hunks {
				if h.Path == "other/b.rs" {
					t.Fatalf("edited decoy file: %+v", h)
				}
			}
		})
	}
}

type namedRenameFixture struct {
	provider, providerText string
	caller, callerText     string
	exportMarker           string
	alias                  string
	cairoRecovery          bool
}

// Required rename coverage is derived directly from grammar.ImportForms:
// every catalogued named-import form that binds must have a fixture here.
var namedRenameFixtures = map[string]namedRenameFixture{
	"javascript": {
		provider: "lib/b.js", providerText: "export function f() { return 1 }\n",
		caller: "lib/m.js", callerText: "import { f } from './b.js';\nexport function g() { return f() }\nexport function keep() { return 2 }\n",
	},
	"typescript": {
		provider: "lib/b.ts", providerText: "export function f(): number { return 1 }\n",
		caller: "lib/m.ts", callerText: "import { f } from './b.js';\nexport function g(): number { return f() }\nexport function keep(): number { return 2 }\n",
	},
	"python": {
		provider: "b.py", providerText: "def f():\n    return 1\n",
		caller: "m.py", callerText: "from b import f\ndef g():\n    return f()\ndef keep():\n    return 2\n",
	},
	"dart": {
		provider: "b.dart", providerText: "int f() => 1;\n",
		caller: "m.dart", callerText: "import 'b.dart' show f;\nint g() => f();\nint keep() => 2;\n",
	},
	"clojure": {
		provider: "b.clj", providerText: "(ns b)\n(defn f [] 1)\n",
		caller: "m.clj", callerText: "(ns m (:require [b :refer [f]]))\n(defn g [] (f))\n(defn keep [] 2)\n",
	},
	"elixir": {
		provider: "b.ex", providerText: "defmodule B do\n  def f(), do: 1\nend\n",
		caller: "m.ex", callerText: "defmodule M do\n  import B, only: [f: 0]\n  def g(), do: f()\n  def keep(), do: 2\nend\n",
	},
	"java": {
		provider: "pkg/B.java", providerText: "package pkg; public class B { public static int f() { return 1; } }\n",
		caller: "M.java", callerText: "import static pkg.B.f; class M { static int g() { return f(); } static int keep() { return 2; } }\n",
	},
	"kotlin": {
		provider: "pkg/B.kt", providerText: "package pkg\nfun f() = 1\n",
		caller: "M.kt", callerText: "import pkg.f\nfun g() = f()\nfun keep() = 2\n",
	},
	"php": {
		provider: "b.php", providerText: "<?php namespace B; function f(){return 1;}\n",
		caller: "m.php", callerText: "<?php namespace M; use function B\\f; function g(){return f();} function keep(){return 2;}\n",
	},
	"scala": {
		provider: "pkg/B.scala", providerText: "package pkg\nobject B { def f() = 1 }\n",
		caller: "M.scala", callerText: "import pkg.B.{f}\nobject M { def g() = f()\n def keep() = 2 }\n",
	},
	"groovy": {
		provider: "pkg/B.groovy", providerText: "package pkg\nclass B { static int f() { 1 } }\n",
		caller: "M.groovy", callerText: "import static pkg.B.f\nclass M { static int g() { f() }\n static int keep() { 2 } }\n",
	},
	"cpp": {
		provider: "b.cpp", providerText: "namespace B { int f() { return 1; } }\n",
		caller: "m.cpp", callerText: "using B::f;\nint g() { return f(); }\nint keep() { return 2; }\n",
	},
	"swift": {
		provider: "B/b.swift", providerText: "public func f() -> Int { 1 }\n",
		caller: "m.swift", callerText: "import func B.f\nfunc g() -> Int { f() }\nfunc keep() -> Int { 2 }\n",
	},
	"julia": {
		provider: "b.jl", providerText: "module B\nf() = 1\nend\n",
		caller: "m.jl", callerText: "using .B: f\ng() = f()\nkeep() = 2\n",
	},
	"perl": {
		provider: "B.pm", providerText: "package B;\nsub f { return 1; }\n",
		caller: "m.pl", callerText: "use B qw(f);\nsub g { return f(); }\nsub keep { return 2; }\n",
	},
	"scheme": {
		provider: "b.scm", providerText: "(define-library (b) (export f) (begin (define (f) 1)))\n",
		caller: "m.scm", callerText: "(import (only (b) f))\n(define (g) (f))\n(define (keep) 2)\n",
		exportMarker: "(export fresh)",
	},
	"commonlisp": {
		provider: "b.lisp", providerText: "(defpackage :b (:export #:f))\n(in-package :b)\n(defun f () 1)\n",
		caller: "m.lisp", callerText: "(defpackage :m (:import-from :b #:f))\n(in-package :m)\n(defun g () (f))\n(defun keep () 2)\n",
		exportMarker: "(:export #:fresh)",
	},
	"solidity": {
		provider: "b.sol", providerText: "pragma solidity ^0.8.0;\nfunction f() pure returns (uint) { return 1; }\n",
		caller: "m.sol", callerText: "pragma solidity ^0.8.0;\nimport {f} from \"./b.sol\";\ncontract M { function g() public pure returns (uint) { return f(); } function keep() public pure returns (uint) { return 2; } }\n",
	},
	"move": {
		provider: "b.move", providerText: "module 0x1::b { public fun f(): u8 { 1 } }\n",
		caller: "m.move", callerText: "module 0x1::m { use 0x1::b::f; fun g(): u8 { f() } fun keep(): u8 { 2 } }\n",
	},
	"hack": {
		provider: "b.hack", providerText: "<?hh\nnamespace B;\nfunction f(): int { return 1; }\n",
		caller: "m.hack", callerText: "<?hh\nnamespace M;\nuse function B\\f;\nfunction g(): int { return f(); }\nfunction keep(): int { return 2; }\n",
	},
	"rust": {
		provider: "b.rs", providerText: "pub fn f() -> i32 { 1 }\n",
		caller: "m.rs", callerText: "use crate::b::f;\nfn g() -> i32 { f() }\nfn keep() -> i32 { 2 }\n",
	},
	"cairo": {
		// The pinned Cairo grammar does not parse `pub` natively, so any
		// exported Cairo function requires RecoveredPublic -> visibility_recovery,
		// which Preview must refuse as incomplete_source.
		provider: "b.cairo", providerText: "pub fn f() -> felt252 { 1 }\n",
		caller: "m.cairo", callerText: "use super::b::f;\nfn g() -> felt252 { f() }\nfn keep() -> felt252 { 2 }\n",
		cairoRecovery: true,
	},
}

func TestRenameThroughResolvedNamedImports(t *testing.T) {
	// Drive required coverage directly from the single import catalog.
	boundCount := 0
	for _, m := range grammar.ImportForms {
		if m.Form != "named" || !importBinds(t, m) {
			continue
		}
		boundCount++
		tc, ok := namedRenameFixtures[m.Lang]
		if !ok {
			t.Fatalf("missing rename fixture for catalog-bound named import %s", m.Lang)
		}
		t.Run(m.Lang, func(t *testing.T) {
			verifyNamedImportRename(t, tc)
		})
	}
	if boundCount == 0 {
		t.Fatal("no catalog-bound named imports found")
	}

	// Verify aliased named imports rewrite definition and import name while
	// preserving the local alias, call site spelling, and unrelated symbols.
	aliased := []struct {
		name string
		tc   namedRenameFixture
	}{
		{
			name: "rust/alias",
			tc: namedRenameFixture{
				provider: "b.rs", providerText: "pub fn f() -> i32 { 1 }\n",
				caller: "m.rs", callerText: "use crate::b::f as h;\nfn g() -> i32 { h() }\nfn keep() -> i32 { 2 }\n",
				alias: "h",
			},
		},
		{
			name: "solidity/alias",
			tc: namedRenameFixture{
				provider: "b.sol", providerText: "pragma solidity ^0.8.0;\nfunction f() pure returns (uint) { return 1; }\n",
				caller: "m.sol", callerText: "pragma solidity ^0.8.0;\nimport {f as h} from \"./b.sol\";\ncontract M { function g() public pure returns (uint) { return h(); } function keep() public pure returns (uint) { return 2; } }\n",
				alias: "h",
			},
		},
		{
			name: "move/alias",
			tc: namedRenameFixture{
				provider: "b.move", providerText: "module 0x1::b { public fun f(): u8 { 1 } }\n",
				caller: "m.move", callerText: "module 0x1::m { use 0x1::b::f as h; fun g(): u8 { h() } fun keep(): u8 { 2 } }\n",
				alias: "h",
			},
		},
		{
			name: "hack/alias",
			tc: namedRenameFixture{
				provider: "b.hack", providerText: "<?hh\nnamespace B;\nfunction f(): int { return 1; }\n",
				caller: "m.hack", callerText: "<?hh\nnamespace M;\nuse function B\\f as h;\nfunction g(): int { return h(); }\nfunction keep(): int { return 2; }\n",
				alias: "h",
			},
		},
		{
			name: "julia/alias",
			tc: namedRenameFixture{
				provider: "b.jl", providerText: "module B\nf() = 1\nend\n",
				caller: "m.jl", callerText: "using .B: f as h\ng() = h()\nkeep() = 2\n",
				alias: "h",
			},
		},
	}
	for _, a := range aliased {
		t.Run(a.name, func(t *testing.T) {
			verifyNamedImportRename(t, a.tc)
		})
	}
}

type directScopeCase struct {
	name         string
	files        workspace
	target       string
	safe         bool
	noUnresolved bool
}

var directScopeCases = []directScopeCase{
	{
		name: "php/bracketed-namespace-body-variable-refused", target: "b.php", safe: false, noUnresolved: true,
		files: workspace{
			"b.php": "<?php namespace B { function f() { return 1; } function bad($x) { return $x; } }\n",
			"m.php": "<?php namespace M; use function B\\f; function g() { return f(); }\n",
		},
	},
	{
		name: "hack/bracketed-namespace-body-variable-refused", target: "b.hack", safe: false, noUnresolved: true,
		files: workspace{
			"b.hack": "<?hh\nnamespace B { function f(): int { return 1; } function bad(int $x): int { return $x; } }\n",
			"m.hack": "<?hh\nnamespace M;\nuse function B\\f;\nfunction g(): int { return f(); }\n",
		},
	},
	{
		name: "perl/block-package-body-variable-refused", target: "B.pm", safe: false, noUnresolved: true,
		files: workspace{
			"B.pm": "package B { sub f { return 1; } sub bad { my $x = shift; return $x; } }\n",
			"m.pl": "use B qw(f);\nsub g { return f(); }\n",
		},
	},
	{
		name: "clojure/mixed-refer-and-wildcard-refused", target: "b.clj", safe: false,
		files: workspace{
			"b.clj": "(ns b)\n(defn f [] 1)\n",
			"c.clj": "(ns c)\n(defn other [] 2)\n",
			"m.clj": "(ns m (:require [b :refer [f]] [c :refer :all]))\n(defn g [] (f))\n",
		},
	},
	{
		name: "clojure/equivalent-whitespace-refer-accepted", target: "b.clj", safe: true,
		files: workspace{
			"b.clj": "(ns b)\n(defn f [] 1)\n",
			"m.clj": "(ns m (:require [b :refer   [f]]))\n(defn g [] (f))\n",
		},
	},
	{
		name: "elixir/import-only-with-extra-option-refused", target: "b.ex", safe: false,
		files: workspace{
			"b.ex": "defmodule B do\n  def f(), do: 1\nend\n",
			"m.ex": "defmodule M do\n  import B, only: [f: 0], except: [h: 0]\n  def g(), do: f()\nend\n",
		},
	},
	{
		name: "elixir/import-only-functions-atom-refused", target: "b.ex", safe: false,
		files: workspace{
			"b.ex": "defmodule B do\n  def f(), do: 1\nend\n",
			"m.ex": "defmodule M do\n  import B, only: :functions\n  def g(), do: f()\nend\n",
		},
	},
	{
		name: "scheme/mixed-only-and-wildcard-import-refused", target: "b.scm", safe: false,
		files: workspace{
			"b.scm": "(define-library (b) (export f) (begin (define (f) 1)))\n",
			"c.scm": "(define-library (c) (export other) (begin (define (other) 2)))\n",
			"m.scm": "(import (only (b) f) (c))\n(define (g) (f))\n",
		},
	},
	{
		name: "commonlisp/mixed-import-from-and-use-refused", target: "b.lisp", safe: false,
		files: workspace{
			"b.lisp": "(defpackage :b (:export #:f))\n(in-package :b)\n(defun f () 1)\n",
			"c.lisp": "(defpackage :c (:export #:other))\n(in-package :c)\n(defun other () 2)\n",
			"m.lisp": "(defpackage :m (:import-from :b #:f) (:use :c))\n(in-package :m)\n(defun g () (f))\n",
		},
	},
	{
		name: "scala/mixed-named-and-wildcard-refused", target: "pkg/B.scala", safe: false,
		files: workspace{
			"pkg/B.scala": "package pkg\nobject B { def f() = 1 }\n",
			"M.scala":     "import pkg.B.{f, _}\nobject M { def g() = f() }\n",
		},
	},
	{
		name: "java/mixed-static-and-wildcard-refused", target: "pkg/B.java", safe: false,
		files: workspace{
			"pkg/B.java": "package pkg; public class B { public static int f() { return 1; } }\n",
			"M.java":     "import static pkg.B.f; import static pkg.B.*; class M { static int g() { return f(); } }\n",
		},
	},
	{
		name: "java/equivalent-whitespace-static-import-accepted", target: "pkg/B.java", safe: true,
		files: workspace{
			"pkg/B.java": "package pkg; public class B { public static int f() { return 1; } }\n",
			"M.java":     "import   static   pkg.B.f; class M { static int g() { return f(); } }\n",
		},
	},
	{
		name: "cpp/mixed-using-decl-and-directive-refused", target: "b.cpp", safe: false,
		files: workspace{
			"b.cpp": "namespace B { int f() { return 1; } }\n",
			"m.cpp": "using B::f;\nusing namespace B;\nint g() { return f(); }\n",
		},
	},
	{
		name: "solidity/mixed-named-and-wildcard-refused", target: "b.sol", safe: false,
		files: workspace{
			"b.sol": "pragma solidity ^0.8.0;\nfunction f() pure returns (uint) { return 1; }\n",
			"m.sol": "pragma solidity ^0.8.0;\nimport {f} from \"./b.sol\";\nimport \"./b.sol\";\ncontract M { function g() public pure returns (uint) { return f(); } }\n",
		},
	},
	{
		name: "move/mixed-member-and-module-use-refused", target: "b.move", safe: false,
		files: workspace{
			"b.move": "module 0x1::b { public fun f(): u8 { 1 } }\n",
			"m.move": "module 0x1::m { use 0x1::b::f; use 0x1::b; fun g(): u8 { f() } }\n",
		},
	},
}

func TestDirectImportScopeRejectsUnsupportedLeaves(t *testing.T) {
	for _, tc := range directScopeCases {
		t.Run(tc.name, func(t *testing.T) {
			src := graph.NewSourceWithBudget(graph.NewCacheWithBudget(nil), tc.files, New(), nil)
			defer src.Close()
			facts, err := src.Load(t.Context(), []string{"calls", "imports"})
			testutil.FailErr(t, "load", err)
			var target string
			for _, d := range facts.Tables["definitions"] {
				if d[1] == "f" && d[4] == tc.target {
					target = d[0].(string)
					break
				}
			}
			if target == "" {
				t.Fatalf("missing definition f in %s", tc.target)
			}
			if tc.noUnresolved && len(facts.Tables["unresolved_calls"]) != 0 {
				t.Fatalf("fixture must have zero unresolved_calls so refusal proves directScope rejection: %v", facts.Tables["unresolved_calls"])
			}
			plan, err := src.Preview(t.Context(), relation.Intent{
				RootID: "fixture", SnapshotID: "view", OperationID: "rename", PlanID: "plan",
				Rename: &relation.Rename{DefinitionID: target, NewName: "fresh"},
			})
			testutil.FailErr(t, "preview", err)
			if tc.safe {
				if plan.Reason != "" || len(plan.Hunks) == 0 {
					t.Fatalf("equivalent formatted import was rejected: %+v", plan)
				}
			} else if plan.Reason == "" || len(plan.Hunks) != 0 {
				t.Fatalf("unsupported leaf was admitted into closed scope: %+v", plan)
			}
		})
	}
}

func verifyNamedImportRename(t *testing.T, tc namedRenameFixture) {
	t.Helper()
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
	if tc.cairoRecovery {
		hasRecovery := false
		for _, row := range facts.Tables["diagnostics"] {
			if row[0] == "visibility_recovery" && row[4] == tc.provider {
				hasRecovery = true
			}
		}
		if plan.Reason != "incomplete_source" || !hasRecovery {
			t.Fatalf("cairo recovery contract changed: plan=%+v diagnostics=%v", plan, facts.Tables["diagnostics"])
		}
		return
	}
	if plan.Reason != "" || len(plan.Hunks) == 0 {
		t.Fatalf("rename failed: %+v diagnostics=%v unresolved=%v", plan, facts.Tables["diagnostics"], facts.Tables["unresolved_calls"])
	}
	edited := applyRenameHunks(t, w, plan.Hunks)
	if tc.exportMarker != "" && !strings.Contains(edited[tc.provider], tc.exportMarker) {
		t.Fatalf("provider export not updated: %q (want %q)", edited[tc.provider], tc.exportMarker)
	}
	if tc.alias != "" && !strings.Contains(edited[tc.caller], tc.alias+"()") {
		t.Fatalf("alias call was altered: %q", edited[tc.caller])
	}
	// Reload edited workspace and verify exact resulting definition, import,
	// call identity, and preserved unrelated symbol.
	after := edited.inspect(t, graph.NewCacheWithBudget(nil), New())
	freshIDs, gIDs, keepIDs := map[any]bool{}, map[any]bool{}, map[any]bool{}
	for _, d := range after.Tables["definitions"] {
		switch {
		case d[1] == "f" && d[4] == tc.provider:
			t.Fatalf("old definition f still present in %s", tc.provider)
		case d[1] == "fresh" && d[4] == tc.provider:
			freshIDs[d[0]] = true
		case d[1] == "g" && d[4] == tc.caller:
			gIDs[d[0]] = true
		case d[1] == "keep" && d[4] == tc.caller:
			keepIDs[d[0]] = true
		}
	}
	if len(freshIDs) == 0 || len(gIDs) == 0 || len(keepIDs) == 0 {
		t.Fatalf("post-rename definitions missing: fresh=%v g=%v keep=%v all=%v", freshIDs, gIDs, keepIDs, after.Tables["definitions"])
	}
	wantImportAlias := "fresh"
	if tc.alias != "" {
		wantImportAlias = tc.alias
	}
	importOK := false
	for _, imp := range after.Tables["imports"] {
		if imp[1] == tc.caller && imp[4] == wantImportAlias && imp[5] == tc.provider && imp[6] == "resolved" {
			importOK = true
		}
	}
	if !importOK {
		t.Fatalf("post-rename import missing (want alias=%q target=%q): %v", wantImportAlias, tc.provider, after.Tables["imports"])
	}
	var resolved []any
	for _, c := range after.Tables["calls"] {
		if gIDs[c[6]] {
			resolved = append(resolved, c[7])
		}
	}
	if len(resolved) != 1 || !freshIDs[resolved[0]] {
		t.Fatalf("post-rename call from g resolved to %v, want one of %v (unresolved=%v)", resolved, freshIDs, after.Tables["unresolved_calls"])
	}
}

func applyRenameHunks(t *testing.T, w workspace, hunks []relation.Hunk) workspace {
	t.Helper()
	out := maps.Clone(w)
	byPath := map[string][]relation.Hunk{}
	for _, h := range hunks {
		if h.Original != "f" || h.Replacement != "fresh" {
			t.Fatalf("unexpected hunk: %+v", h)
		}
		byPath[h.Path] = append(byPath[h.Path], h)
	}
	for p, list := range byPath {
		text := out[p]
		var b strings.Builder
		pos := 0
		for _, h := range list {
			if h.Start < pos || h.End > len(text) || text[h.Start:h.End] != h.Original {
				t.Fatalf("invalid hunk span %+v in %q", h, text)
			}
			b.WriteString(text[pos:h.Start])
			b.WriteString(h.Replacement)
			pos = h.End
		}
		b.WriteString(text[pos:])
		out[p] = b.String()
	}
	return out
}
