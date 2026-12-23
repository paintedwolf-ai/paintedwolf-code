package sourceparse

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
)

func TestDocumentBindingsAtOriginalSpans(t *testing.T) {
	cases := []struct {
		path, text, from, to string
		links                int
	}{
		{"Dockerfile", "FROM alpine AS base\nFROM alpine\nCOPY --from=base /src /dst\nCOPY --from=other /x /y\n", "--from=base", "base", 1},
		{"a.tf", "locals { a = 1 }\noutput \"x\" { value = local.a }\n# local.a\n", "a", "a", 1},
		{"a.html", "<label for=\"a\">A</label><input id=\"a\">", "\"a\"", "\"a\"", 1},
		{"a.html", "<label for=\"a\">A</label><input id=\"a\"><input id=\"a\">", "\"a\"", "\"a\"", 0},
		{"a.html", `<label for="a">A</label><input id="a" type="hidden">`, `"a"`, `"a"`, 0},
		{"a.html", `<label for="a">A</label><p id="a">a</p>`, `"a"`, `"a"`, 0},
		{"a.xml", "<a xmlns:b=\"urn:outer\"><x xmlns:b=\"urn:inner\"><b:c/></x></a>", "b:c", "\"urn:inner\"", 1},
		{"a.yaml", "a: &base 1\nb: *base\nc: \"*base\"\n", "base", "base", 1},
		{"a.yaml", "a: &base 1\n---\nb: *base\n", "base", "base", 0},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			w := workspace{tc.path: tc.text}
			f := w.inspect(t, graph.NewCacheWithBudget(nil), New())
			spans := map[any]string{}
			for _, r := range f.Tables["nodes"] {
				spans[r[0]] = tc.text[r[6].(int64):r[7].(int64)]
			}
			matches := 0
			for _, r := range f.Tables["edges"] {
				if r[2] == "resolves" && spans[r[0]] == tc.from && spans[r[1]] == tc.to && r[3] == "proven" {
					matches++
				}
			}
			if matches != tc.links {
				t.Fatalf("matched %d, want %d in %+v, refs %+v", matches, tc.links, spans, f.Tables["refs"])
			}
		})
	}
}

func TestPointerAndSelectorDistinguishSyntaxFromText(t *testing.T) {
	w := workspace{"a.json": "{\"a/b\": [{\"~leaf\":1}],\"~leaf\":2}", "a.promql": "rate(metric[5m])"}
	r := w.inspect(t, graph.NewCacheWithBudget(nil), New())
	found := false
	for _, n := range r.Tables["nodes"] {
		if n[1] == "number" && n[2] == "/a~1b/0/~0leaf" {
			found = true
		}
	}
	if !found {
		t.Errorf("missing escaped pointer: %v", r.Tables["nodes"])
	}
	for _, e := range r.Tables["edges"] {
		if e[2] == "selector_input" {
			return
		}
	}
	t.Error("range selector has no input edge")
}

func TestModuleAndScopeExclusions(t *testing.T) {
	for _, tc := range []struct {
		use, source, path, decl string
		target                  bool
	}{
		{"app/out.tf", "output \"x\" { value = local.a }\n", "app/locals.tf", "locals { a = 1 }\n", true},
		{"app/out.tf", "output \"x\" { value = local.a }\n", "other/locals.tf", "locals { a = 1 }\n", false},
		{"a.proto", "syntax=\"proto3\"; import \"b.proto\"; message A { B value = 1; }", "b.proto", "syntax=\"proto3\"; message B {}", true},
		{"a.proto", "syntax=\"proto3\"; import \"b.proto\"; message A { B value = 1; }", "b.proto", "syntax=\"proto3\"; message Wrapper { message B {} }", false},
		{"a.proto", "syntax=\"proto3\"; import \"b.proto\"; message A { B value = 1; }", "b.proto", "syntax=\"proto3\"; package another; message B {}", false},
	} {
		w := workspace{tc.use: tc.source, tc.path: tc.decl}
		r := w.inspect(t, graph.NewCacheWithBudget(nil), New())
		paths := map[any]any{}
		for _, row := range r.Tables["nodes"] {
			paths[row[0]] = row[3]
		}
		refs := r.Tables["refs"]
		if len(refs) != 1 || refs[0][4] != tc.use || (paths[refs[0][2]] == tc.path) != tc.target {
			t.Errorf("incorrect binding %v: %v", tc, refs)
		}
	}
}

func TestDuplicateAndBoundedPointers(t *testing.T) {
	const dup = `{"a":1,"\u0061":2}`
	deep := strings.Repeat("[", 512) + "1" + strings.Repeat("]", 512)
	for doc, reason := range map[string]string{dup: "duplicate_key", deep: "pointer_limit"} {
		w := workspace{"input.json": doc}
		r := w.inspect(t, graph.NewCacheWithBudget(nil), New())
		seen := false
		for _, diag := range r.Tables["diagnostics"] {
			if diag[0] == reason && diag[2] == "nodes" && diag[7] != nil {
				seen = true
			}
		}
		if !seen {
			t.Errorf("missing %s: %v", reason, r.Tables["diagnostics"])
		}
		ids := map[any]bool{}
		for _, n := range r.Tables["nodes"] {
			if n[1] == "number" && n[2] == "/a" {
				ids[n[0]] = true
			}
		}
		if doc == dup && len(ids) != 2 {
			t.Error("collapsed decoded duplicate keys")
		}
	}
}

func TestStructuralSourceTargetsThroughSQL(t *testing.T) {
	const query = `SELECT s.path,s.start_byte,s.end_byte,d.path,d.start_byte,d.end_byte FROM refs r JOIN nodes s ON s.id=r.id JOIN nodes d ON d.id=r.target_id WHERE r.resolution='resolved';`
	for _, tc := range []struct{ use, text, site, decl, body, target string }{
		{"Dockerfile", "FROM alpine AS base\nFROM alpine\nCOPY --from=base /x /y\n", "--from=base", "", "", "base"},
		{"a.tf", "output \"x\" { value = local.total }\n", "total", "locals.tf", "locals { total = 1 }\n", "total"},
		{"a.proto", `syntax="proto3"; import "b.proto"; message A { B data = 1; }`, "B", "b.proto", `syntax="proto3"; message B {}`, "message B {}"},
		{"a.xml", `<w xmlns:p="a"><x xmlns:p="b"><p:item/></x></w>`, "p:item", "", "", `"b"`},
		{"a.html", `<input id="q"><label for="q">Name</label>`, `"q"`, "", "", `"q"`},
		{"a.yaml", "a: &base 1\nb: *base\n", "base", "", "", "base"},
	} {
		t.Run(tc.use, func(t *testing.T) {
			w := workspace{tc.use: tc.text}
			if tc.decl == "" {
				tc.decl = tc.use
			} else {
				w[tc.decl] = tc.body
			}
			i, j := strings.LastIndex(tc.text, tc.site), strings.Index(w[tc.decl], tc.target)
			if i < 0 || j < 0 {
				t.Fatal("unwitnessed syntax")
			}
			want := fmt.Sprintf("%s|%d|%d|%s|%d|%d\n", tc.use, i, i+len(tc.site), tc.decl, j, j+len(tc.target))
			c := managed(t, w)
			for range 2 {
				if got := c.query(t, query, 0); got != want {
					t.Fatalf("resolved %q, expected %q", got, want)
				}
			}
			if int(c.p.ParseCount()) != len(w) {
				t.Fatal("reparsed unchanged document")
			}
		})
	}
	w := workspace{"a.json": `{"a/b":[{"x~y":42}]}`, "a.promql": "rate(metric[5m])"}
	c := managed(t, w)
	if got := c.query(t, "SELECT name FROM nodes WHERE kind='number' AND path='a.json';", 0); got != "/a~1b/0/x~0y\n" {
		t.Fatalf("escaped pointer: %q", got)
	}
	if got := c.query(t, "SELECT s.start_byte,s.end_byte,d.start_byte FROM edges e JOIN nodes s ON s.id=e.source_id JOIN nodes d ON d.id=e.target_id WHERE e.kind='selector_input';", 3); got != "5|15|0\n" {
		t.Fatalf("selector input: %q", got)
	}
}
