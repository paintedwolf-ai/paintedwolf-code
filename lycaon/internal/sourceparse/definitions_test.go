package sourceparse

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse/testdata/grammar"
)

// sampleDefinitionSites declares the exact number of non-module definition
// sites in each grammar.Samples fixture. Every supported grammar must appear
// here so a duplicate definition emission fails across the whole catalog.
var sampleDefinitionSites = map[string]int{
	"apex":       3, // class A, f, g
	"bash":       1, // f
	"c":          2, // f, g
	"c_sharp":    3, // class A, F, G
	"cairo":      1, // g
	"circom":     2, // template T, G
	"clojure":    1, // g
	"commonlisp": 1, // labels f
	"cpp":        3, // namespace A, f, g
	"dart":       1, // g
	"dockerfile": 1, // stage base
	"elixir":     2, // defmodule A, def g
	"go":         1, // g
	"groovy":     2, // class A, f
	"hack":       4, // namespace A, class B, f, g
	"hcl":        1, // local a
	"html":       1, // input id a
	"java":       2, // class A, g
	"javascript": 1, // g
	"json":       2, // a/b, leaf
	"jsonnet":    2, // local f, field a
	"julia":      3, // module A, f, g
	"kotlin":     1, // g
	"lua":        2, // f, g
	"move":       3, // module A, f, g
	"ocaml":      3, // module A, f, g
	"perl":       3, // package A, f, g
	"php":        2, // namespace A, g
	"powershell": 1, // Foo
	"promql":     0, // expression only
	"proto":      1, // message A
	"python":     1, // g
	"ql":         2, // f, g
	"r":          2, // f, g
	"ruby":       2, // module A, f
	"rust":       3, // mod a, f, g
	"scala":      2, // object A, g
	"scheme":     1, // letrec f
	"solidity":   4, // library A, f, contract B, g
	"swift":      2, // f, g
	"typescript": 1, // g
	"vue":        1, // f
	"xml":        1, // xmlns:b
	"yaml":       1, // &base
}

// TestDefinitionCountMatchesDeclaredSites verifies that every supported
// grammar records exactly one definitions row per declared definition site
// (plus one module row per file), with no duplicate emissions from wrapper
// nodes.
func TestDefinitionCountMatchesDeclaredSites(t *testing.T) {
	supported := filekind.SupportedLanguages()
	samples := make(map[string]struct{ path, text string }, len(grammar.Samples))
	for _, s := range grammar.Samples {
		samples[s.Lang] = struct{ path, text string }{s.Path, s.Text}
	}
	for _, lang := range supported {
		s, ok := samples[lang]
		if !ok {
			t.Errorf("grammar %s missing from grammar.Samples", lang)
			continue
		}
		want, ok := sampleDefinitionSites[lang]
		if !ok {
			t.Errorf("grammar %s missing from sampleDefinitionSites", lang)
			continue
		}
		t.Run(lang, func(t *testing.T) {
			checkDefinitionSites(t, workspace{s.path: s.text}, want)
		})
	}
	for lang := range sampleDefinitionSites {
		if !slices.Contains(supported, lang) {
			t.Errorf("sampleDefinitionSites has unsupported grammar %s", lang)
		}
	}
	t.Run("commonlisp/defun", func(t *testing.T) {
		checkDefinitionSites(t, workspace{"a.lisp": "(defun f () 1)\n(defun g () (f))\n"}, 2)
	})
	t.Run("jsonnet/object_fields", func(t *testing.T) {
		checkDefinitionSites(t, workspace{"a.jsonnet": "local f(x) = x;\n{ g(): f(1), h: function(y) f(y), a: 1 }\n"}, 4)
	})
}

func checkDefinitionSites(t *testing.T, files workspace, wantNonModule int) {
	t.Helper()
	requireWellFormed(t, files)
	r := files.inspect(t, graph.NewCacheWithBudget(nil), New())
	modules := 0
	nonModule := 0
	type siteKey struct {
		path string
		name string
		line int64
		col  int64
	}
	seen := map[siteKey]bool{}
	var rows []string
	for _, row := range r.Tables["definitions"] {
		name := row[1].(string)
		kind := row[3].(string)
		path := row[4].(string)
		line := row[5].(int64)
		col := row[6].(int64)
		rows = append(rows, fmt.Sprintf("%s(%s@%d:%d)", name, kind, line, col))
		if kind == "module" {
			modules++
			continue
		}
		nonModule++
		k := siteKey{path, name, line, col}
		if seen[k] {
			t.Errorf("duplicate definition row at %+v; all=%v", k, rows)
		}
		seen[k] = true
	}
	if modules != len(files) {
		t.Errorf("got %d module rows, want %d; all=%v", modules, len(files), rows)
	}
	if nonModule != wantNonModule {
		t.Errorf("got %d non-module definition rows, want %d; all=%v", nonModule, wantNonModule, rows)
	}
}

// TestJsonnetObjectFieldCallAttribution verifies that calls inside Jsonnet
// object field functions are attributed to the field's function definition
// rather than to the enclosing module.
func TestJsonnetObjectFieldCallAttribution(t *testing.T) {
	const src = "local f(x) = x;\n{\n  g(): f(1),\n  h: function(x) f(x),\n  u(): missing(1),\n}\n"
	files := workspace{"a.jsonnet": src}
	requireWellFormed(t, files)
	c := managed(t, files)

	// Each field function must have exactly one definition row of kind function.
	defs := c.query(t, "SELECT name,kind FROM definitions WHERE name IN ('f','g','h','u') ORDER BY name", 3)
	const wantDefs = "f|function\ng|function\nh|function\nu|function\n"
	if defs != wantDefs {
		t.Fatalf("definitions:\n%s\nwant:\n%s", defs, wantDefs)
	}

	// Resolved calls inside g() and h must have caller_id equal to that
	// field function's definition id, not the module's id.
	resolved := c.query(t, `SELECT d.name,d.kind,c.caller_id=d.id,t.name
 FROM calls c
 JOIN definitions d ON d.id=c.caller_id
 JOIN definitions t ON t.id=c.callee_id
 ORDER BY c.line`, 3)
	const wantResolved = "g|function|1|f\nh|function|1|f\n"
	if resolved != wantResolved {
		t.Fatalf("resolved calls:\n%s\nwant:\n%s", resolved, wantResolved)
	}

	// Unresolved calls inside u() must also have caller_id equal to u's id.
	unresolved := c.query(t, `SELECT d.name,d.kind,u.caller_id=d.id,u.spelling
 FROM unresolved_calls u
 JOIN definitions d ON d.id=u.caller_id
 ORDER BY u.line`, 3)
	const wantUnresolved = "u|function|1|missing\n"
	if unresolved != wantUnresolved {
		t.Fatalf("unresolved calls:\n%s\nwant:\n%s", unresolved, wantUnresolved)
	}

	// No call in this file should be attributed to the enclosing module.
	modCalls := strings.TrimSpace(c.query(t, `SELECT count(*) FROM (
 SELECT caller_id FROM calls
 UNION ALL
 SELECT caller_id FROM unresolved_calls
) x JOIN definitions d ON d.id=x.caller_id WHERE d.kind='module'`, 3))
	if modCalls != "0" {
		t.Fatalf("got %s calls attributed to module, want 0", modCalls)
	}
}
