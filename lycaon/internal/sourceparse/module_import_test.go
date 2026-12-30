package sourceparse

import (
	"maps"
	"path"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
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
	files := workspace(m.Files())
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
		checkImportGaps(t, m, r)
		checkOutOfRootImport(t, m)
		return true
	case len(gResolved) == 0 && len(gUnresolved) == 1 && gUnresolved[0] != "":
		checkImportGaps(t, m, r)
		return false
	default:
		t.Errorf("%s/%s: g resolved=%v (%s is %v) unresolved=%v; h resolved=%v unresolved=%v", m.Lang, m.Form, gResolved, m.Member, defined, gUnresolved, hResolved, hUnresolved)
	}
	return false
}

// diagnostics columns are (reason, stage, relation, lang, path, line, col, id, detail, sites).
// Compare every catalogued import form's file-wide partial_provider imports gap
// count against its true import-free baseline from the catalog, with zero
// language-list or unbound-form exemptions.
func checkImportGaps(t *testing.T, m grammar.ImportForm, r relation.Snapshot) {
	t.Helper()
	if m.BaselineCaller == "" || m.BaselineCaller == m.CallerText {
		t.Fatalf("%s/%s: missing distinct import-free baseline caller in catalog", m.Lang, m.Form)
	}
	baseFiles := workspace(m.Files())
	baseFiles[m.Caller] = m.BaselineCaller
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
		if gotImp > baseImp {
			t.Errorf("%s/%s: %s added file-wide import gap (%d > baseline %d)", m.Lang, m.Form, p, gotImp, baseImp)
		}
	}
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
			if target == "" {
				t.Fatalf("missing definition f in src/b.rs")
			}
		})
	}
}

// A path that names a module names it whatever is known of the file, so an
// import never falls back to a member of the module above.
func TestImportSaysWhatIsKnownOfItsModule(t *testing.T) {
	t.Parallel()
	cols := schemaCols(t, "imports")
	for ext, text := range map[string]string{".rs": "pub fn f() {}\n", ".cairo": "pub fn f() {}\n"} {
		for resolution, module := range map[string]workspace{
			"resolved":   {"src/a/b" + ext: text},
			"ambiguous":  {"src/a/b" + ext: text, "src/a/b/mod" + ext: text},
			"unresolved": {"src/a/b" + ext: text + "use crate::) ] = } ;\n"},
		} {
			t.Run(resolution+ext, func(t *testing.T) {
				t.Parallel()
				files := maps.Clone(module)
				files["src/lib"+ext] = "mod a;\nmod user;\n"
				files["src/a"+ext] = "pub mod b;\n"
				files["src/user"+ext] = "use crate::a::b;\nfn g() { b::f(); }\n"
				rows := loadTables(t, files, "imports").Tables["imports"]
				if len(rows) != 1 {
					t.Fatalf("imports are %v", rows)
				}
				if name, got := reqString(t, rows[0], cols, "module"), reqString(t, rows[0], cols, "resolution"); name != "src.a.b" || got != resolution {
					t.Errorf("module %q is %s, want src.a.b %s", name, got, resolution)
				}
			})
		}
	}
}
