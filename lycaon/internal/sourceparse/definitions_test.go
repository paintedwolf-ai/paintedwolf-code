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
	"dockerfile": 3, // FROM alpine, stage base, FROM alpine
	"elixir":     2, // defmodule A, def g
	"go":         1, // g
	"groovy":     2, // class A, f
	"hack":       4, // namespace A, class B, f, g
	"hcl":        3, // locals section, local a, output section
	"html":       1, // input id a
	"java":       2, // class A, g
	"javascript": 1, // g
	"json":       2, // a/b, leaf
	"jsonnet":    2, // local f, field a
	"julia":      3, // module A, f, g
	"kotlin":     1, // g
	"lua":        2, // f, g
	"move":       3, // module A, f, g
	"ocaml":      4, // module A, f, module B, g
	"perl":       3, // package A, f, g
	"php":        2, // namespace A, g
	"powershell": 1, // Foo
	"promql":     1, // metric
	"proto":      2, // message A, field b
	"python":     1, // g
	"ql":         2, // f, g
	"r":          2, // f, g
	"ruby":       2, // module A, f
	"rust":       3, // mod a, f, g
	"scala":      2, // object A, g
	"scheme":     1, // letrec f
	"solidity":   4, // library A, f, contract B, g
	"swift":      2, // f, g
	"tsx":        1, // g
	"typescript": 1, // g
	"vue":        1, // f
	"xml":        2, // tag a, xmlns:b
	"yaml":       3, // field a, &base, field b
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

func checkDefinitionSites(t *testing.T, files workspace, wantDeclared int) {
	t.Helper()
	requireWellFormed(t, files)
	r := files.inspect(t, graph.NewCacheWithBudget(nil), New())
	type siteKey struct {
		path string
		name string
		line int64
		col  int64
	}
	rootSeen := map[string]bool{}
	seen := map[siteKey]bool{}
	var rows []string
	for _, row := range r.Tables["definitions"] {
		name := row[1].(string)
		kind := row[3].(string)
		path := row[4].(string)
		line := row[5].(int64)
		col := row[6].(int64)
		rows = append(rows, fmt.Sprintf("%s(%s@%d:%d)", name, kind, line, col))
		if kind == "module" && !rootSeen[path] {
			rootSeen[path] = true
			continue
		}
		k := siteKey{path, name, line, col}
		if seen[k] {
			t.Errorf("duplicate definition row at %+v; all=%v", k, rows)
		}
		seen[k] = true
	}
	wantTotal := len(files) + wantDeclared
	if len(rows) != wantTotal {
		t.Errorf("got %d definition rows, want %d (%d file root + %d declared); all=%v", len(rows), wantTotal, len(files), wantDeclared, rows)
	}
}

// TestJsonnetObjectFieldCallAttribution verifies that calls inside Jsonnet
// object field functions are attributed to the field's function definition
// rather than to the enclosing module.
func TestJsonnetObjectFieldCallAttribution(t *testing.T) {
	const src = "local f(x) = x;\n{\n  g(): f(1),\n  p(x): f(x),\n  h: function(x) f(x),\n  u(): missing(1),\n}\n"
	files := workspace{"a.jsonnet": src}
	requireWellFormed(t, files)
	c := managed(t, files)

	// Each field function must have exactly one definition row of kind function.
	defs := c.query(t, "SELECT name,kind FROM definitions WHERE name IN ('f','g','p','h','u') ORDER BY name", 0)
	const wantDefs = "f|function\ng|function\nh|function\np|function\nu|function\n"
	if defs != wantDefs {
		t.Errorf("definitions:\n%s\nwant:\n%s", defs, wantDefs)
	}

	// Resolved calls inside g(), p(x), and h must have caller_id equal to that
	// field function's definition id, not the module's id.
	resolved := c.query(t, `SELECT d.name,d.kind,c.caller_id=d.id,t.name
 FROM calls c
 JOIN definitions d ON d.id=c.caller_id
 JOIN definitions t ON t.id=c.callee_id
 ORDER BY c.line`, 3)
	const wantResolved = "g|function|1|f\np|function|1|f\nh|function|1|f\n"
	if resolved != wantResolved {
		t.Errorf("resolved calls:\n%s\nwant:\n%s", resolved, wantResolved)
	}

	// Unresolved calls inside u() must also have caller_id equal to u's id.
	unresolved := c.query(t, `SELECT d.name,d.kind,u.caller_id=d.id,u.spelling
 FROM unresolved_calls u
 JOIN definitions d ON d.id=u.caller_id
 ORDER BY u.line`, 3)
	const wantUnresolved = "u|function|1|missing\n"
	if unresolved != wantUnresolved {
		t.Errorf("unresolved calls:\n%s\nwant:\n%s", unresolved, wantUnresolved)
	}

	// No call in this file should be attributed to the enclosing module.
	modCalls := strings.TrimSpace(c.query(t, `SELECT count(*) FROM (
 SELECT caller_id FROM calls
 UNION ALL
 SELECT caller_id FROM unresolved_calls
) x JOIN definitions d ON d.id=x.caller_id WHERE d.kind='module'`, 3))
	if modCalls != "0" {
		t.Errorf("got %s calls attributed to module, want 0", modCalls)
	}
}

// TestDefinitionsCompleteForEverySupportedLanguage verifies that querying
// definitions over any well-formed file in every supported language completes
// with status 0 (no partial_provider gap), while malformed files still report
// incomplete (status 3) and unsupported files (Markdown, CSS, SQL) are omitted
// from folder listings per docs/supported-languages.md.
func TestDefinitionsCompleteForEverySupportedLanguage(t *testing.T) {
	samples := make(map[string]struct{ path, text string }, len(grammar.Samples))
	for _, s := range grammar.Samples {
		samples[s.Lang] = struct{ path, text string }{s.Path, s.Text}
	}
	for _, lang := range filekind.SupportedLanguages() {
		s, ok := samples[lang]
		if !ok {
			t.Errorf("grammar %s missing from grammar.Samples", lang)
			continue
		}
		t.Run(lang, func(t *testing.T) {
			w := workspace{"dir/" + s.path: s.text}
			requireWellFormed(t, w)
			c := managed(t, w)
			got := c.query(t, "SELECT path, line, kind, name FROM definitions WHERE path LIKE 'dir/%' ORDER BY path, line", 0)
			if got == "" {
				t.Fatalf("empty definitions for %s", lang)
			}
			gaps := strings.TrimSpace(c.query(t, "SELECT count(*) FROM diagnostics WHERE relation='definitions' AND reason='partial_provider'", 0))
			if gaps != "0" {
				t.Fatalf("partial_provider diagnostics for %s definitions = %s, want 0", lang, gaps)
			}
		})
	}

	t.Run("mixed_java_php_and_unsupported_files", func(t *testing.T) {
		w := workspace{
			"mix/Greeter.java": "package demo;\npublic class Greeter {\n  private final String prefix = \"hi\";\n  public String greet(String name) {\n    if (name == null) return prefix;\n    return prefix + \" \" + name;\n  }\n}\n",
			"mix/greeter.php":  "<?php\nnamespace Demo;\nfunction greet(string $name): string {\n  return \"hi \" . $name;\n}\n",
			"mix/greeter.go":   "package demo\nfunc greet(name string) string { return name }\n",
			"mix/README.md":    "# Demo\n\n## Section\n",
			"mix/style.css":    ".btn { color: red; }\n",
			"mix/schema.sql":   "CREATE TABLE items (id INTEGER PRIMARY KEY);\n",
		}
		c := managed(t, w)
		got := c.query(t, "SELECT path, line, kind, name FROM definitions WHERE path LIKE 'mix/%' ORDER BY path, line", 0)
		for _, want := range []string{
			"mix/Greeter.java|2|class|Greeter",
			"mix/Greeter.java|4|function|greet",
			"mix/greeter.php|3|function|greet",
			"mix/greeter.go|2|function|greet",
		} {
			if !strings.Contains(got, want) {
				t.Errorf("missing %q in definitions:\n%s", want, got)
			}
		}
		for _, absent := range []string{"README.md", "style.css", "schema.sql"} {
			if strings.Contains(got, absent) {
				t.Errorf("unsupported file %s unexpectedly present in definitions:\n%s", absent, got)
			}
		}

		byName := c.query(t, "SELECT path, kind, name FROM definitions WHERE name = 'greet' ORDER BY path", 0)
		const wantByName = "mix/Greeter.java|function|greet\nmix/greeter.go|function|greet\nmix/greeter.php|function|greet\n"
		if byName != wantByName {
			t.Errorf("definitions by name:\n%s\nwant:\n%s", byName, wantByName)
		}

		// A malformed file in the same folder must still mark definitions incomplete.
		w["mix/Broken.java"] = "public class Broken { void f( }\n"
		_ = c.query(t, "SELECT path, line, kind, name FROM definitions WHERE path LIKE 'mix/%' ORDER BY path, line", 3)
	})
}
