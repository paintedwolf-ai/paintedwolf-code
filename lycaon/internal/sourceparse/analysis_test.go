package sourceparse

import (
	"context"
	"crypto/sha256"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tsparse/tsparsetest"
)

type workspace map[string]string

func (w workspace) Identity() graph.Identity {
	return graph.Identity{RootID: "fixture", Label: "sample", SnapshotID: "view", Visibility: "owner"}
}
func (w workspace) Files(context.Context) ([]graph.File, error) {
	var files []graph.File
	for path, text := range w {
		files = append(files, graph.File{Path: path, Lang: filekind.LanguageForPath(path), Digest: fmt.Sprintf("%x", sha256.Sum256([]byte(text))), Size: int64(len(text))})
	}
	return files, nil
}
func (w workspace) Read(_ context.Context, f graph.File) ([]byte, error) {
	return []byte(w[f.Path]), nil
}

// digests is what a request records of the files its rows came from.
func (w workspace) digests(t *testing.T) map[string]string {
	t.Helper()
	files, err := w.Files(t.Context())
	testutil.FailErr(t, "read source digests", err)
	out := map[string]string{}
	for _, f := range files {
		out[f.Path] = f.Digest
	}
	return out
}
func (w workspace) Validate(context.Context) error { return nil }

// countParses counts every parse run under the returned context.
func countParses(ctx context.Context) (context.Context, *tsparsetest.Counter) {
	parses := new(tsparsetest.Counter)
	counted := parses.Count(ctx)
	return counted, parses
}

func (w workspace) inspect(t *testing.T, c *graph.Cache, p *Parser) relation.Snapshot {
	t.Helper()
	return w.inspectWithin(t.Context(), t, c, p)
}

func (w workspace) inspectWithin(ctx context.Context, t *testing.T, c *graph.Cache, p *Parser) relation.Snapshot {
	t.Helper()
	s := graph.NewSourceWithBudget(c, w, p, nil)
	t.Cleanup(func() { testutil.FailErr(t, "release snapshot", s.Close()) })
	r, err := s.Load(ctx, []string{"calls", "nodes", "edges", "imports", "coverage"})
	testutil.FailErr(t, "bind workspace", err)
	return r
}
func edges(rows [][]any, from, to string) bool {
	for _, r := range rows {
		if r[0] == from && r[1] == to {
			return true
		}
	}
	return false
}

func TestLexicalAliasesAndDirectResultOwnership(t *testing.T) {
	files := workspace{
		"helpers.py": "def f(x):\n    return x\n",
		"other.py":   "def f(x):\n    return x\n",
		"app.py":     "from helpers import f as h\ndef run(x):\n    h(x); h(x)\n    return h(h(x))\ndef shadow(h):\n    return h(2)\n",
	}
	c, p := graph.NewCacheWithBudget(nil), New()
	ctx, parses := countParses(t.Context())
	for range 2 {
		r := files.inspectWithin(ctx, t, c, p)
		calls := r.Tables["calls"]
		if len(calls) != 4 || len(r.Tables["unresolved_calls"]) != 1 {
			t.Fatalf("calls=%v unresolved=%v definitions=%v", calls, r.Tables["unresolved_calls"], r.Tables["definitions"])
		}
		for i, row := range calls {
			if row[0] != "app.run" || row[1] != "helpers.f" || (row[4] == int64(1)) != (i == 2) {
				t.Fatalf("wrong call: %v", row)
			}
			if !edges(r.Tables["edges"], row[5].(string), row[7].(string)) {
				t.Fatalf("missing call evidence: %v", row)
			}
		}
		if calls[0][5] == calls[1][5] || parses.Load() != 3 {
			t.Fatalf("identity or repeated parsing: %v (%d)", calls, parses.Load())
		}
	}
	files["helpers.py"] = "def renamed(x):\n    return x\n"
	r := files.inspectWithin(ctx, t, c, p)
	if len(r.Tables["calls"]) != 0 || len(r.Tables["unresolved_calls"]) != 5 || parses.Load() != 4 {
		t.Fatalf("stale dependency after edit: %v", r.Tables["calls"])
	}
}

func TestCairoUseAndRecoveryCoverage(t *testing.T) {
	files := workspace{"a.cairo": "pub fn f() -> felt252 { 1 }\n", "b.cairo": "use a::f;\nfn g() -> felt252 { f() }\n"}
	p, c := New(), graph.NewCacheWithBudget(nil)
	r := files.inspect(t, c, p)
	if calls := r.Tables["calls"]; len(calls) != 1 || calls[0][1] != "a.f" {
		t.Fatalf("cross module call: %v, imports: %v", calls, r.Tables["imports"])
	}
	files["a.cairo"] = "fn f() -> felt252 { 1 }\n"
	if private := files.inspect(t, c, p); len(private.Tables["calls"]) != 0 {
		t.Errorf("private function crossed module: %v", private.Tables["calls"])
	}
	files["a.cairo"] = "mod a { pub fn f() -> felt252 { 1 } } use a::f; fn g() -> felt252 { f() }"
	r = files.inspect(t, c, p)
	if len(r.Tables["calls"]) != 0 {
		t.Errorf("malformed scope lent a target: %v", r.Tables["calls"])
	}
	for _, row := range r.Tables["coverage"] {
		if row[0] == "a.cairo" && row[1] == "calls" && row[2] == int64(0) {
			return
		}
	}
	t.Fatalf("missing parser gap: %v", r.Tables["diagnostics"])
}

func TestRustTailAndSemicolon(t *testing.T) {
	files := workspace{"src.rs": "fn f()->i32{1}\nfn g()->i32{f()}\nfn h(){f();}\n"}
	r := files.inspect(t, graph.NewCacheWithBudget(nil), New())
	calls := r.Tables["calls"]
	if len(calls) != 2 || calls[0][4] != int64(1) || calls[1][4] != int64(0) {
		t.Fatalf("tail semantics lost: %v", calls)
	}
}

func TestRelationScopeAndIncompleteZero(t *testing.T) {
	w := workspace{"a.py": "def f():\n    pass\n", "payload.json": "{\"name\": \"f()\"}"}
	p, c := New(), graph.NewCacheWithBudget(nil)
	ctx, parses := countParses(t.Context())
	s := graph.NewSourceWithBudget(c, w, p, nil)
	defer s.Close()
	for _, name := range []string{"snapshot", "capabilities", "files"} {
		_, err := s.Load(ctx, []string{name})
		testutil.FailErr(t, "metadata only", err)
		if parses.Load() != 0 {
			t.Fatalf("%s parsed source", name)
		}
	}
	first, err := s.Load(ctx, []string{"calls"})
	testutil.FailErr(t, "load calls", err)
	if len(first.Tables["calls"]) != 0 || len(first.Tables["unresolved_calls"]) != 0 {
		t.Fatalf("invented call: %+v", first.Tables)
	}
	for _, table := range []string{"nodes", "imports", "arguments", "edges", "base_calls", "changes"} {
		if _, ok := first.Tables[table]; ok {
			t.Fatalf("eager %s", table)
		}
	}
	for _, r := range first.Tables["coverage"] {
		if r[1] == "calls" && r[2] != int64(1) {
			t.Fatalf("missing proof: %v", r)
		}
	}
	more, err := s.Load(ctx, []string{"edges"})
	testutil.FailErr(t, "load edges", err)
	if len(more.Tables["edges"]) == 0 || parses.Load() != 2 {
		t.Errorf("warm reload: parses=%d", parses.Load())
	}
	broken := workspace{"broken.py": "def f(:\n    pass\n"}
	result := broken.inspect(t, c, p)
	for _, r := range result.Tables["coverage"] {
		if r[1] == "calls" && r[2] == int64(0) {
			return
		}
	}
	t.Fatalf("missing syntax gap: %+v", result.Tables["diagnostics"])
}
