package sourceparse

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
)

// macroCalls are projects in which a macro or event and a function share a
// name. Each wanted line gives a call and the declaration it runs, or the
// reason it has none and what else has the name.
var macroCalls = []struct {
	name  string
	files workspace
	want  []string
}{
	{"rust one file", workspace{"src/lib.rs": "macro_rules! f { () => {} }\nfn f() {}\nfn g() {\n f!();\n f();\n println!();\n}\n"}, []string{
		"src/lib.rs:4 macro src/lib.rs:1",
		"src/lib.rs:5 function src/lib.rs:2",
		"src/lib.rs:6 undeclared_macro",
	}},
	{"rust order", workspace{"src/lib.rs": "fn a() {\n f!();\n}\nmacro_rules! f { () => {} }\nfn b() {\n f!();\n}\nmacro_rules! f { () => { 1 } }\nfn c() {\n f!();\n}\n"}, []string{
		"src/lib.rs:10 macro src/lib.rs:8",
		"src/lib.rs:2 undeclared_macro macro src/lib.rs:4 macro src/lib.rs:8",
		"src/lib.rs:6 macro src/lib.rs:4",
	}},
	{"rust modules", workspace{
		"src/lib.rs":       "mod early;\n#[macro_use]\nmod macros;\nmacro_rules! h { () => {} }\nmod late;\n",
		"src/early.rs":     "fn a() {\n f!();\n}\n",
		"src/macros.rs":    "macro_rules! f { () => {} }\nfn f() {}\n",
		"src/late.rs":      "mod deep;\nfn a() {\n f!();\n h!();\n}\n",
		"src/late/deep.rs": "fn a() {\n f!();\n}\n",
	}, []string{
		"src/early.rs:2 undeclared_macro macro src/macros.rs:1",
		"src/late.rs:3 macro src/macros.rs:1",
		"src/late.rs:4 macro src/lib.rs:4",
		"src/late/deep.rs:2 macro src/macros.rs:1",
	}},
	{"rust paths", workspace{
		"src/lib.rs":    "mod macros;\nmod user;\n",
		"src/macros.rs": "macro_rules! f { () => {} }\npub(crate) use f;\nmacro_rules! h { () => {} }\n",
		"src/user.rs":   "use crate::macros::f;\nuse other::h;\nfn a() {\n f!();\n h!();\n other::f!();\n}\n",
	}, []string{
		"src/user.rs:4 macro src/macros.rs:1",
		"src/user.rs:5 undeclared_macro macro src/macros.rs:3",
		"src/user.rs:6 undeclared_macro macro src/macros.rs:1",
	}},
	{"julia", workspace{"a.jl": "module A\nmacro f(x) x end\nf(x) = x\ng() = @f(1)\nh() = f(1)\nend\nk() = A.@f(1)\nl() = @other(1)\n"}, []string{
		"a.jl:4 macro a.jl:2",
		"a.jl:5 function a.jl:3",
		"a.jl:7 macro a.jl:2",
		"a.jl:8 undeclared_macro",
	}},
	{"solidity", workspace{"a.sol": "interface I { event E(uint x); }\nfunction E(uint x) pure {}\ncontract B {\n event F(uint x);\n function g() public {\n  emit F(1);\n  E(1);\n  emit E(1);\n  emit I.E(1);\n }\n}\n"}, []string{
		"a.sol:6 event a.sol:4",
		"a.sol:7 function a.sol:2",
		"a.sol:8 undeclared_event event a.sol:1",
		"a.sol:9 event a.sol:1",
	}},
	{"c", workspace{"a.c": "#define f(x) ((x) + 1)\nint h(int x) { return x; }\nint g() {\n f(1);\n h(1);\n return 0;\n}\n"}, []string{
		"a.c:4 macro a.c:1",
		"a.c:5 function a.c:2",
	}},
}

func TestMacrosAndEventsRunTheirOwnKind(t *testing.T) {
	t.Parallel()
	for _, tc := range macroCalls {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := callTargets(t, tc.files); !slices.Equal(got, tc.want) {
				t.Errorf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
			}
			assertDocAndSummaryParity(t, tc.name, tc.files)
		})
	}
}

func loadTables(t *testing.T, w workspace, tables ...string) relation.Snapshot {
	t.Helper()
	cache := graph.NewCacheWithBudget(nil)
	defer func() { testutil.FailErr(t, "close cache", cache.Close()) }()
	source := graph.NewSourceWithBudget(cache, w, New(), nil)
	defer func() { testutil.FailErr(t, "close source", source.Close()) }()
	snap, err := source.Load(t.Context(), tables)
	testutil.FailErr(t, "load tables", err)
	return snap
}

func callTargets(t *testing.T, w workspace) (out []string) {
	t.Helper()
	snap := loadTables(t, w, "calls", "unresolved_calls", "call_candidates", "definitions")
	declared := map[string]string{}
	cols := schemaCols(t, "definitions")
	for _, row := range snap.Tables["definitions"] {
		declared[reqString(t, row, cols, "id")] = fmt.Sprintf(" %s %s:%d", reqString(t, row, cols, "kind"), reqString(t, row, cols, "path"), reqInt64(t, row, cols, "line"))
	}
	candidates := map[string][]string{}
	cols = schemaCols(t, "call_candidates")
	for _, row := range snap.Tables["call_candidates"] {
		site := reqString(t, row, cols, "site_id")
		candidates[site] = append(candidates[site], declared[reqString(t, row, cols, "candidate_id")])
	}
	cols = schemaCols(t, "calls")
	for _, row := range snap.Tables["calls"] {
		out = append(out, fmt.Sprintf("%s:%d%s", reqString(t, row, cols, "path"), reqInt64(t, row, cols, "line"), declared[reqString(t, row, cols, "callee_id")]))
	}
	cols = schemaCols(t, "unresolved_calls")
	for _, row := range snap.Tables["unresolved_calls"] {
		others := candidates[reqString(t, row, cols, "site_id")]
		slices.Sort(others)
		out = append(out, fmt.Sprintf("%s:%d %s%s", reqString(t, row, cols, "path"), reqInt64(t, row, cols, "line"), reqString(t, row, cols, "reason"), strings.Join(others, "")))
	}
	slices.Sort(out)
	return out
}

// A definition carries the name written where it is declared, without the
// blanks and quotes around it.
func TestDefinitionNamesAreTheTextOfTheirDeclaration(t *testing.T) {
	t.Parallel()
	sources := callSources(t)
	for _, lang := range filekind.SupportedLanguages() {
		t.Run(lang, func(t *testing.T) {
			t.Parallel()
			for _, s := range sources[lang] {
				for _, d := range definitionNames(t, s) {
					if strings.Trim(d.name, " \t\r\n\"'`") != d.name || !strings.Contains(d.text, d.name) {
						t.Errorf("%s: %q names %q", s.name, d.name, d.text)
					}
				}
			}
		})
	}
}

type definitionName struct{ name, text string }

func definitionNames(t *testing.T, s callSource) (out []definitionName) {
	t.Helper()
	snap := loadTables(t, workspace{s.path: s.text}, "definitions", "nodes")
	text := map[string]string{}
	cols := schemaCols(t, "nodes")
	for _, row := range snap.Tables["nodes"] {
		// The name of an XML prefix stands before the value it names.
		start := strings.LastIndexByte(s.text[:reqInt64(t, row, cols, "start_byte")], '\n') + 1
		text[reqString(t, row, cols, "id")] = s.text[start:reqInt64(t, row, cols, "end_byte")]
	}
	for _, row := range snap.Tables["nodes"] {
		// What holds a JavaScript function value also names it.
		if kind := reqString(t, row, cols, "kind"); kind == "arrow_function" || kind == "function_expression" {
			text[reqString(t, row, cols, "id")] = text[reqString(t, row, cols, "parent_id")]
		}
	}
	cols = schemaCols(t, "definitions")
	for _, row := range snap.Tables["definitions"] {
		// The file itself and a function without a name have a made-up one.
		name := reqString(t, row, cols, "name")
		if reqString(t, row, cols, "kind") == "module" && !strings.Contains(s.text, name) || strings.HasPrefix(name, "<anonymous@") {
			continue
		}
		out = append(out, definitionName{name, text[reqString(t, row, cols, "id")]})
	}
	return out
}
