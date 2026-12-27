package shell

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
)

// Use denied approvals to replay the same generation without publishing.
// Keep the destructive SQL and object counts identical across variations.
func TestApprovalBinding(t *testing.T) {
	h := fixtureHost(t)
	invoke(t, h, "initial", 0, "", mainPath, "BEGIN;CREATE TABLE local(n);INSERT INTO local VALUES(1);COMMIT")
	invoke(t, h, "input", 0, "", "/db/peer.db", "BEGIN;CREATE TABLE remote(n);INSERT INTO remote VALUES(1);COMMIT")
	const prefix = `ATTACH '/db/peer.db' AS p;
.parameter set :n 1
CREATE TEMP TABLE choices AS SELECT n FROM p.remote WHERE n=:n;
SAVEPOINT mark; ROLLBACK TO mark; RELEASE mark;
`
	const deletion = "DELETE FROM local WHERE n IN (SELECT n FROM choices);"
	request := func(before string, generation int64) Write {
		t.Helper()
		var seen []Write
		sentinel := errors.New("approval needed")
		r, err := Run(t.Context(), Invocation{Broker: h, Budget: h, Args: []string{mainPath}, OperationID: "request", Stdin: strings.NewReader(before + deletion), AdmitWrite: func(_ context.Context, w Write) error {
			seen = append(seen, w)
			return sentinel
		}})
		if !errors.Is(err, sentinel) || len(seen) != 1 || len(r.Commits) != 0 {
			t.Fatalf("request: %+v %v %+v", r, err, seen)
		}
		w := seen[0]
		if len(w.Peers) != 1 || w.Peers["rootB"] != generation || w.Digest == "" || w.Prefix == "" || !w.Destructive || w.PriorRows["local"] != 1 || len(w.Sources) < 2 {
			t.Fatal(w)
		}
		return w
	}
	first := request(prefix, 1)
	if request(prefix, 1).Digest != first.Digest {
		t.Fatal("unstable request")
	}
	for _, change := range [][2]string{{":n 1", ":n '1'"}, {"WHERE n=:n", "WHERE n<>:n"}, {"ROLLBACK TO mark;", ""}} {
		if changed := request(strings.Replace(prefix, change[0], change[1], 1), 1); changed.Digest == first.Digest || changed.Prefix == first.Prefix {
			t.Fatal(change)
		}
	}
	detached := request(prefix+"DETACH p;", -1)
	invoke(t, h, "advance", 0, "", "/db/peer.db", "UPDATE remote SET n=2")
	if request(prefix, 2).Digest == first.Digest || request(prefix+"DETACH p;", -1).Digest == detached.Digest {
		t.Fatal("peer changed")
	}
	invoke(t, h, "unchanged", 0, "1\n", "-readonly", mainPath, "SELECT n FROM local")
}

type approvalGraph struct {
	*testHost
	token, manifest string
}

func (g *approvalGraph) Open(ctx context.Context, path string, ro bool) (*Lease, error) {
	l, err := g.testHost.Open(ctx, path, ro)
	if err == nil {
		l.Source = g
	}
	return l, err
}
func (g *approvalGraph) Load(ctx context.Context, names []string) (relation.Snapshot, error) {
	data, err := g.testHost.Load(ctx, names)
	data.ID = g.token
	data.ContentDigest = g.manifest
	return data, err
}

func TestApprovalExecutionScope(t *testing.T) {
	h := graphHost(t)
	g := &approvalGraph{h, "first", "inventory"}
	invoke(t, h, "seed", 0, "", mainPath, "BEGIN;CREATE TABLE targets(n);INSERT INTO targets VALUES('work');COMMIT")
	var selected string
	bind := func(sql string) string {
		t.Helper()
		var digest string
		stop := errors.New("waiting review")
		_, err := Run(t.Context(), Invocation{Args: []string{mainPath, sql}, Broker: g, Budget: h, OperationID: "op", AdmitWrite: func(_ context.Context, w Write) error {
			digest = w.Digest
			for _, src := range w.Sources {
				if src.Relation == "calls" {
					selected = src.Snapshot
				}
			}
			return stop
		}})
		if !errors.Is(err, stop) || digest == "" {
			t.Fatal(sql, err)
		}
		return digest
	}
	set := func(token string) {
		g.token = token
		h.facts["snapshot"][0][1] = token
		h.facts["calls"][0][5] = token + "-site"
	}
	const names = "DELETE FROM targets WHERE n IN (SELECT callee FROM calls)"
	const temp = "CREATE TEMP TABLE q AS SELECT callee FROM calls; DELETE FROM targets WHERE n IN (SELECT callee FROM q)"
	const ids = "DELETE FROM targets WHERE n IN (SELECT site_id FROM calls)"
	const token = "DELETE FROM targets WHERE n IN (SELECT snapshot_id FROM snapshot)"
	set("first")
	initial, prefix, explicit, observed := bind(names), bind(temp), bind(ids), bind(token)
	set("second")
	if bind(names) != initial || selected != "second" {
		t.Error("unchanged values")
	}
	if bind(temp) != prefix {
		t.Error("unchanged TEMP")
	}
	if bind(ids) == explicit {
		t.Error("explicit site changed")
	}
	if bind(token) == observed {
		t.Error("explicit token changed")
	}
	for _, test := range []func(){
		func() { g.manifest = "changed" },
		func() { h.facts["coverage"][0][3] = int64(2) },
		func() { h.facts["calls"][0][1] = "other" },
	} {
		before := bind(names)
		test()
		if bind(names) == before {
			t.Fatal("changed evidence reused approval")
		}
	}
	h.facts["calls"] = [][]any{}
	before := bind(names)
	g.manifest = "empty revision"
	if bind(names) == before {
		t.Fatal("empty result not bound")
	}
}

func TestApprovedScalarUpdate(t *testing.T) {
	h := graphHost(t)
	h.facts["definitions"] = [][]any{
		{"caller", "Caller", "src.Caller", "function", "source.go", int64(2), int64(6), "go"},
		{"next", "Updated", "src.Updated", "function", "source.go", int64(3), int64(6), "go"},
	}
	h.facts["coverage"] = [][]any{{"source.go", "definitions", int64(1), int64(2), int64(0)}}
	invoke(t, h, "seed", 0, "", mainPath, "CREATE TABLE names(value TEXT);INSERT INTO names VALUES ('original')")
	const q = "SELECT name FROM definitions WHERE name!='Caller' ORDER BY name LIMIT 1"
	invoke(t, h, "read", 0, "Updated\n", mainPath, q)
	invoke(t, h, "change", 0, "", mainPath, "UPDATE names SET value=("+q+")")
	invoke(t, h, "verify", 0, "Updated|text\n", mainPath, "SELECT value,typeof(value) FROM names")
}

func TestReviewEffects(t *testing.T) {
	h := fixtureHost(t)
	invoke(t, h, "seed", 0, "", mainPath, `BEGIN;
        CREATE TABLE records(id INTEGER PRIMARY KEY,value TEXT);
        CREATE TABLE linked(n REFERENCES records(id) ON UPDATE CASCADE ON DELETE CASCADE);
        INSERT INTO records VALUES(1,'unchanged');
        INSERT INTO linked VALUES(1); COMMIT`)
	for _, test := range []struct {
		sql            string
		effect, nested schema.WriteEffect
	}{
		{"DELETE FROM records", schema.EffectDeleteAll, schema.EffectDelete},
		{"DELETE FROM main.records WHERE id=1", schema.EffectDeleteFiltered, schema.EffectDelete},
		{"UPDATE records SET id=2 WHERE value='private literal'", schema.EffectUpdateFiltered, schema.EffectUpdate},
		{"UPDATE records SET value=(SELECT 'redact' WHERE id=1)", schema.EffectUpdateAll, ""},
		{"WITH inputs AS (SELECT 1 WHERE 1) DELETE FROM records WHERE id IN inputs", schema.EffectDelete, schema.EffectDelete},
		{"INSERT OR REPLACE INTO records VALUES(1,'private literal')", schema.EffectReplace, ""},
		{"ALTER TABLE records DROP COLUMN value", schema.EffectDropColumn, ""},
		{"DROP TABLE records", schema.EffectDropTable, schema.EffectDelete},
	} {
		t.Run(string(test.effect), func(t *testing.T) {
			refused := errors.New("refused")
			in := transferOwner(h, "refuse", mainPath)
			in.Args = append(in.Args, test.sql)
			in.AdmitWrite = func(_ context.Context, w Write) error {
				if !w.Destructive || w.Effects["records"] != test.effect || test.nested != "" && w.Effects["linked"] != test.nested {
					t.Fatalf("missing review for %q: %+v", test.sql, w)
				}
				return refused
			}
			r, err := Run(t.Context(), in)
			if !errors.Is(err, refused) || len(r.Commits) != 0 {
				t.Fatal(test.sql, err, r)
			}
			invoke(t, h, "read", 0, "unchanged|1\n", "-readonly", mainPath, "SELECT value,n FROM records JOIN linked ON records.id=linked.n")
		})
	}
}

// Place the current execution on each side of a stored generation in raw
// provenance order. Both the current write and a TEMP prefix use this mix.
func TestApprovalSavedAndCurrent(t *testing.T) {
	h := graphHost(t)
	h.facts["definitions"] = [][]any{
		{"old", "Previous", "src.Previous", "function", "source.go", int64(2), int64(6), "go"},
	}
	h.facts["coverage"] = [][]any{{"source.go", "definitions", int64(1), int64(1), int64(0)}}
	invoke(t, h, "initial", 0, "", mainPath, "CREATE TABLE names AS SELECT name AS value FROM definitions")
	g := &approvalGraph{h, "", "inventory"}
	read := func(token, name, prefix string) Write {
		t.Helper()
		g.token = token
		h.facts["snapshot"][0][1] = token
		h.facts["definitions"][0] = []any{token, name, "src." + name, "function", "source.go", int64(2), int64(6), "go"}
		var got Write
		stop := errors.New("review required")
		const update = "UPDATE names SET value=(SELECT name FROM definitions WHERE name!='Caller' ORDER BY name LIMIT 1)"
		r, err := Run(t.Context(), Invocation{Args: []string{mainPath, prefix + update}, Broker: g, Budget: h, OperationID: "review", AdmitWrite: func(_ context.Context, w Write) error { got = w; return stop }})
		if !errors.Is(err, stop) || len(r.Commits) != 0 || got.Digest == "" || !got.Destructive {
			t.Fatalf("review %+v %v", got, err)
		}
		var raw []string
		for _, src := range got.Sources {
			if src.Relation == "definitions" {
				raw = append(raw, src.Snapshot)
			}
		}
		if len(raw) != 2 || !(raw[0] == "pinned" && raw[1] == token || raw[0] == token && raw[1] == "pinned") {
			t.Fatal("lost generation evidence", raw)
		}
		return got
	}
	for _, prefix := range []string{"", "CREATE TEMP TABLE joined AS SELECT value,name FROM names CROSS JOIN definitions;"} {
		first := read("aaa", "Updated", prefix)
		retry := read("zzz", "Updated", prefix)
		if first.Digest != retry.Digest || first.Prefix != retry.Prefix || first.Prefix == "" && prefix != "" {
			t.Fatalf("unstable consent %+v %+v", first, retry)
		}
		changed := read("zzz", "Changed", prefix)
		if retry.Digest == changed.Digest || prefix != "" && retry.Prefix == changed.Prefix {
			t.Fatal("different projected values reused consent")
		}
	}
	invoke(t, h, "unchanged", 0, "Previous\n", mainPath, "SELECT value FROM names")
}

func TestScriptArgumentsKeepBinaryValuesSeparateFromText(t *testing.T) {
	for _, bad := range []string{"SELECT '\xff'", ".parameter set :key '\xfe'"} {
		h := fixtureHost(t)
		var out strings.Builder
		result, err := Run(t.Context(), Invocation{
			Args:   []string{mainPath, ".mode list", "SELECT hex(x'ff');", bad, "SELECT 2;"},
			Broker: h, Budget: h, Stdout: &out,
		})
		var stop *StatementError
		if !errors.As(err, &stop) || Kind(err) != Syntax || stop.At.Line != 3 || out.String() != "FF\n" {
			t.Fatalf("argument %q: stop %+v, error %v, output %q", bad, stop, err, out.String())
		}
		if len(result.Statements) != 1 || result.Statements[0].Index != 2 || stop.Index != result.Statements[0].Index+1 {
			t.Fatalf("completed statements %+v, stopped at %d", result.Statements, stop.Index)
		}
	}
}
