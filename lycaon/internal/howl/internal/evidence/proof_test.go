package evidence

import (
	"testing"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/internal/sqlconn"
	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"modernc.org/sqlite"
)

func TestNarrowingRequiresBoundCallColumn(t *testing.T) {
	ctx := t.Context()
	db, c, err := sqlconn.Open(ctx, sqlite.NewPrivateDriver(), ":memory:?_dqs=0")
	if err != nil {
		t.Fatalf("open proof control: %v", err)
	}
	defer db.Close()
	defer c.Close()
	if _, err := c.ExecContext(ctx, schema.Reference()); err != nil {
		t.Fatalf("install schema: %v", err)
	}
	a := admit.Policy{Objects: map[string]schema.Object{}, Schemas: map[string]bool{"main": true}}
	for _, test := range []struct {
		sql  string
		want Scope
	}{
		{"SELECT path FROM calls WHERE 'path'='path'", Scope{}},
		{"SELECT callee FROM calls WHERE 'callee'='callee'", Scope{}},
		{"SELECT * FROM calls WHERE callee='a' OR 1", Scope{}},
		{"SELECT * FROM calls WHERE callee='a' ORDER BY (SELECT count(*) FROM calls)", Scope{}},
		{"SELECT * FROM calls WHERE callee='a' COLLATE NOCASE", Scope{}},
		{"SELECT * FROM calls WHERE path=:path", Scope{Path: "dir/a.py"}},
		{"SELECT name FROM definitions WHERE path='p0017.go'", Scope{Path: "p0017.go"}},
		{"SELECT d.name FROM definitions d WHERE d.path=:path", Scope{Path: "dir/a.py"}},
		{"SELECT path FROM definitions WHERE 'path'='path'", Scope{}},
		{"SELECT name FROM definitions WHERE path='x' COLLATE NOCASE", Scope{}},
		{"SELECT * FROM nodes WHERE path=:path", Scope{Path: "dir/a.py"}},
		{"SELECT f.lang FROM files f WHERE f.path='a.py'", Scope{Path: "a.py"}},
		{"SELECT path FROM files WHERE 'path'='path'", Scope{}},
		{"SELECT path FROM nodes WHERE path='s' COLLATE NOCASE", Scope{}},
		{"SELECT f.path FROM files f,nodes n WHERE n.path='a.py'", Scope{}},
		{"SELECT count(*) FROM main.calls c WHERE c.callee='a''b' AND c.path='x' GROUP BY caller ORDER BY caller LIMIT 10", Scope{Path: "x", Callee: "a'b"}},
		{"SELECT * FROM calls WHERE path LIKE 'v4/core/%'", Scope{Prefix: "v4/core/"}},
		{"SELECT * FROM calls WHERE path like 'In/%' AND callee='f'", Scope{Prefix: "In/", Callee: "f"}},
		{"SELECT * FROM calls WHERE path LIKE 'v4/core/'", Scope{}},
		{"SELECT * FROM calls WHERE path LIKE '%'", Scope{}},
		{"SELECT * FROM calls WHERE path LIKE 'a%b%'", Scope{}},
		{"SELECT * FROM calls WHERE path LIKE 'a_b%'", Scope{Prefix: "a_b"}},
		{"SELECT * FROM calls WHERE path LIKE 'a\\%' ESCAPE '\\'", Scope{}},
		{"SELECT * FROM calls WHERE path NOT LIKE 'a%'", Scope{}},
		{"SELECT * FROM calls WHERE callee LIKE 'a%'", Scope{}},
		{"SELECT * FROM calls WHERE path LIKE 'a%' AND path LIKE 'b%'", Scope{}},
	} {
		toks, _, err := sqlconn.Lex(c, test.sql)
		if err != nil {
			t.Fatalf("lex: %v", err)
		}
		p, err := a.Compile(t.Context(), c, test.sql, toks)
		if err != nil {
			t.Fatalf("prepare %s: %v", test.sql, err)
		}
		got := Recognize(p, map[string]any{":path": "dir/a.py"})
		if got != test.want {
			t.Errorf("%s got %+v want %+v", test.sql, got, test.want)
		}
	}
}
func TestEvidence(t *testing.T) {
	s := relation.Snapshot{ID: "x", Tables: map[string][][]any{
		"coverage":         {{"file", "calls", int64(0), int64(1), nil}},
		"unresolved_calls": {{"site", "caller", "f", "file", int64(1), int64(1), "ambiguous", int64(1)}},
		"diagnostics":      {{"ambiguous", "resolution", "calls", "go", "file", nil, nil, "site", nil, int64(1)}},
		"call_candidates":  {{"site", "b", "lexical"}},
	}}
	check := func(target string, partial bool) {
		t.Helper()
		reason := Reason(s, "calls", nil, Scope{CalleeID: target})
		if (reason != "") != partial {
			t.Errorf("target %s expected partial %t, reason %q", target, partial, reason)
		}
	}
	check("a", false)
	check("b", true)
	check("", true)
	candidates := s.Tables["call_candidates"]
	s.Tables["call_candidates"] = nil
	check("a", true)
	s.Tables["call_candidates"] = candidates
	s.Tables["unresolved_calls"][0][columns().siteBounded] = int64(0)
	check("a", true)
	s.Tables["coverage"] = nil
	check("a", true)
}

// The unresolved count is the call sites that may belong to the answer: one per
// resolution diagnostic of an unresolved site, and one per site a compact
// projection records without its identity. A site whose candidates are all
// known and exclude the wanted callee is not one of them.
func TestUnresolvedCountsSitesInScope(t *testing.T) {
	site := func(id, caller, path, reason string) []any {
		return []any{id, caller, "f", path, int64(1), int64(1), reason, int64(0)}
	}
	diagnostic := func(reason, path string, entity any) []any {
		return []any{reason, "resolution", "calls", "python", path, nil, nil, entity, nil, int64(1)}
	}
	bounded := site("s4", "c4", "e.py", "ambiguous_target")
	bounded[7] = int64(1)
	s := relation.Snapshot{ID: "x", Tables: map[string][][]any{
		"call_candidates":  {{"s4", "t1", "lexical_binding"}, {"s4", "t2", "lexical_binding"}},
		"unresolved_calls": {bounded, site("s1", "c1", "a.py", "dynamic_receiver"), site("s2", "c2", "a.py", "shadowed_binding"), site("s3", "c1", "b.py", "unresolved_target")},
		"diagnostics": {
			diagnostic("dynamic_receiver", "a.py", "s1"), diagnostic("shadowed_binding", "a.py", "s2"), diagnostic("unresolved_target", "b.py", "s3"),
			diagnostic("ambiguous_target", "e.py", "s4"),
			// A gap on a resolved site and a gap on another relation omit no site.
			diagnostic("unknown_result_use", "a.py", "resolved"),
			{"dynamic_receiver", "resolution", "refs", "python", "a.py", nil, nil, "s1", nil, int64(1)},
			diagnostic("dynamic_receiver", "c.py", nil), {"import_binding", "resolution", "calls", "python", "c.py", nil, nil, nil, nil, int64(3)},
		},
	}}
	for _, tc := range []struct {
		scope Scope
		want  int64
	}{
		{Scope{}, 8},
		{Scope{CalleeID: "t1"}, 8},
		{Scope{CalleeID: "t3"}, 7},
		{Scope{Path: "e.py", CalleeID: "t2"}, 1},
		{Scope{Path: "e.py", CalleeID: "t3"}, 0},
		{Scope{Path: "a.py"}, 2},
		{Scope{Path: "a.py", CallerID: "c1"}, 1},
		{Scope{Path: "c.py"}, 4},
		{Scope{Path: "d.py"}, 0},
	} {
		if got := Unresolved(s, tc.scope); got != tc.want {
			t.Errorf("scope %+v counted %d unresolved sites, want %d", tc.scope, got, tc.want)
		}
	}
}

// An unknown use of a call's result concerns the answer only where that call can
// be in it.
func TestResultUseConcernsItsOwnCall(t *testing.T) {
	s := relation.Snapshot{ID: "x", Tables: map[string][][]any{
		"coverage":    {{"a.py", "calls", int64(0), int64(9)}},
		"calls":       {{"a.run", "b.seed", "a.py", int64(1), nil, "s1", "c1", "t1", int64(1), "unknown", "python"}},
		"diagnostics": {{"unknown_result_use", "resolution", "calls", "python", "a.py", nil, nil, "s1", nil}},
	}}
	shown := map[string]bool{"returned": true}
	for _, tc := range []struct {
		scope Scope
		cols  map[string]bool
		want  bool
	}{
		{Scope{}, shown, true}, {Scope{}, nil, false},
		{Scope{Callee: "b.seed"}, shown, true}, {Scope{Callee: "b.other"}, shown, false},
		{Scope{CalleeID: "t1"}, shown, true}, {Scope{CalleeID: "t2"}, shown, false},
		{Scope{CallerID: "c1"}, shown, true}, {Scope{CallerID: "c2"}, shown, false},
	} {
		if got := Reason(s, "calls", tc.cols, tc.scope); (got != "") != tc.want {
			t.Errorf("scope %+v showing %v: reason %q, want one: %v", tc.scope, tc.cols, got, tc.want)
		}
	}
}

// Files left out at the resource limit are counted once each, whatever the
// number of relations they were left out of, and only within a path scope.
func TestLimitedFilesCountsEachOmittedFileInScope(t *testing.T) {
	gap := func(reason, rel, path string) []any {
		return []any{reason, "parse", rel, "go", path, nil, nil, nil, nil, int64(1)}
	}
	s := relation.Snapshot{ID: "x", Tables: map[string][][]any{"diagnostics": {
		gap("resource_limit", "calls", "a.go"), gap("resource_limit", "definitions", "a.go"),
		gap("resource_limit", "calls", "b.go"), gap("parse_error", "calls", "c.go"),
		{"inventory_partial", "inventory", "files", nil, nil, nil, nil, nil, nil, int64(1)},
	}}}
	for _, tc := range []struct {
		scope Scope
		want  int64
	}{{Scope{}, 2}, {Scope{Path: "a.go"}, 1}, {Scope{Path: "c.go"}, 0}} {
		if got := LimitedFiles(s, tc.scope); got != tc.want {
			t.Errorf("scope %+v counted %d files left out, want %d", tc.scope, got, tc.want)
		}
	}
}
