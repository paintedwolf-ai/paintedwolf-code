package shell_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	evidenceOwn  = "CREATE TABLE own(id INTEGER PRIMARY KEY, v); INSERT INTO own VALUES(1,'mine')"
	evidencePeer = "CREATE TABLE facts(id INTEGER PRIMARY KEY, v); INSERT INTO facts VALUES(1,'theirs')"
)

func admitAll(context.Context, shell.Write) error { return nil }

func evidencePair(t *testing.T) (own, peer *publishHarness) {
	t.Helper()
	hs := newPublishRoots(t, "root-A", "root-B")
	hs[0].seed(t, evidenceOwn)
	hs[1].seed(t, evidencePeer)
	return hs[0], hs[1]
}

// stagePeer stages the statements on own with the peer database attached.
func stagePeer(t *testing.T, own, peer *publishHarness, stmts ...string) shell.Staging {
	t.Helper()
	st, err := own.stager.Stage(t.Context(), own.operand)
	testutil.FailErr(t, "stage", err)
	t.Cleanup(func() { _ = st.Close() })
	r, err := shell.OpenStaged(t.Context(), shell.Invocation{
		Args: []string{own.operand}, Budget: own.budget,
		Broker: stageOnlyBroker{Broker: own.broker, operand: own.operand, stage: st},
	})
	testutil.FailErr(t, "open staged", err)
	run := func(text string, args ...any) {
		c, err := r.Execute(text, shell.Parameters{Positional: args})
		testutil.FailErr(t, "execute "+text, err)
		testutil.FailErr(t, "close cursor", c.Close())
	}
	run("ATTACH DATABASE ? AS peer", peer.operand)
	for _, stmt := range stmts {
		run(stmt)
	}
	testutil.FailErr(t, "close reader", r.Close())
	return st
}

func (h *publishHarness) publishRequest(st shell.Staging, operation string, admit func(context.Context, shell.Write) error) shell.PublishStagedRequest {
	return shell.PublishStagedRequest{
		Invocation: shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: operation, AdmitWrite: admit},
		Stage:      st,
	}
}

// savedEvidence lists the roots and relations each saved object depends on.
func (h *publishHarness) savedEvidence(t *testing.T) map[string][]string {
	t.Helper()
	db, err := sql.Open("sqlite", h.committed)
	testutil.FailErr(t, "open committed", err)
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(t.Context(), "SELECT name,kind,evidence FROM howl_objects")
	testutil.FailErr(t, "evidence", err)
	defer func() { _ = rows.Close() }()
	out := map[string][]string{}
	for rows.Next() {
		var name, kind, data string
		testutil.FailErr(t, "scan evidence", rows.Scan(&name, &kind, &data))
		var sources []shell.Source
		testutil.FailErr(t, "decode evidence", json.Unmarshal([]byte(data), &sources))
		list := []string{kind}
		for _, src := range sources {
			list = append(list, src.Root+"/"+src.Relation+"/"+src.Reason)
		}
		slices.Sort(list)
		out[name] = list
	}
	testutil.FailErr(t, "evidence rows", rows.Err())
	return out
}

// A change saved through the staged route must carry the same evidence, and
// stop being readable at the same revocation, as the shell statement does.
func TestPublishedEvidenceMatchesShell(t *testing.T) {
	for name, stmts := range map[string][]string{
		"new table":       {"CREATE TABLE made AS SELECT v FROM peer.facts"},
		"existing insert": {"INSERT INTO own(v) SELECT v FROM peer.facts"},
		"existing update": {"UPDATE own SET v=(SELECT v FROM peer.facts)"},
		"through temp":    {"CREATE TEMP TABLE held AS SELECT v FROM peer.facts", "INSERT INTO own(v) SELECT v FROM held"},
		"through a table": {"CREATE TABLE step AS SELECT v FROM peer.facts", "INSERT INTO own(v) SELECT v FROM step", "DROP TABLE step"},
		"view and index":  {"CREATE TABLE made AS SELECT v FROM peer.facts", "CREATE VIEW seen AS SELECT v FROM made", "CREATE INDEX by_v ON made(v)"},
		"renamed":         {"INSERT INTO own(v) SELECT v FROM peer.facts", "ALTER TABLE own RENAME TO moved"},
		"own rows only":   {"INSERT INTO own(v) VALUES('more')"},
	} {
		t.Run(name, func(t *testing.T) {
			direct, directPeer := evidencePair(t)
			script := "ATTACH '" + directPeer.operand + "' AS peer;" + strings.Join(stmts, ";")
			res, err := shell.Run(t.Context(), shell.Invocation{Args: []string{direct.operand, script}, Broker: direct.broker, Budget: direct.budget, OperationID: "direct", AdmitWrite: admitAll})
			if err != nil || res.Status != 0 {
				t.Fatalf("shell route: %+v %v", res, err)
			}
			own, peer := evidencePair(t)
			st := stagePeer(t, own, peer, stmts...)
			if _, _, err := publishStaged(t.Context(), own.publishRequest(st, "staged", admitAll)); err != nil {
				t.Fatalf("staged route: %v", err)
			}
			want, got := direct.savedEvidence(t), own.savedEvidence(t)
			if !maps.EqualFunc(want, got, slices.Equal) {
				t.Fatalf("saved evidence\nshell:  %v\nstaged: %v", want, got)
			}
			read := func(h *publishHarness, object string) error {
				_, err := shell.Run(t.Context(), shell.Invocation{Args: []string{"-readonly", h.operand, "SELECT count(*) FROM " + object}, Broker: h.broker, Budget: h.budget, Stdout: io.Discard})
				return err
			}
			for object, sources := range want {
				if sources[len(sources)-1] == "index" || slices.Contains(sources, "index") {
					continue
				}
				derived := slices.ContainsFunc(sources, func(s string) bool { return strings.HasPrefix(s, peer.key+"/") })
				testutil.FailErr(t, "read "+object, read(own, object))
				own.registry.setVisible("root-B", false)
				if err := read(own, object); (err != nil) != derived {
					t.Errorf("%s derived=%t, read after revocation: %v", object, derived, err)
				}
				own.registry.setVisible("root-B", true)
			}
		})
	}
}

// Revoking a contributing root at any point before the review must refuse
// before a person is asked to approve it and before anything is saved.
func TestPublicationRequiresContributingRoots(t *testing.T) {
	for _, revokedAt := range []string{"", "approve"} {
		t.Run("before "+revokedAt, func(t *testing.T) {
			own, peer := evidencePair(t)
			st := stagePeer(t, own, peer, "INSERT INTO own(v) SELECT v FROM peer.facts")
			before := own.generation(t)
			asked := false
			req := own.publishRequest(st, "revoked", func(context.Context, shell.Write) error { asked = true; return nil })
			if revokedAt == "" {
				own.registry.setVisible("root-B", false)
			}
			req.BeforeStep = func(_ context.Context, step string) error {
				if step == revokedAt {
					own.registry.setVisible("root-B", false)
				}
				return nil
			}
			if _, _, err := publishStaged(t.Context(), req); err == nil || asked {
				t.Fatalf("published rows from a revoked root: asked=%t err=%v", asked, err)
			}
			if got := own.generation(t); got != before {
				t.Fatalf("generation %d after refusal, want %d", got, before)
			}
		})
	}
}

func (r *publishRegistry) setVisible(id string, visible bool) {
	r.Lock()
	defer r.Unlock()
	for i := range r.inv.Roots {
		if r.inv.Roots[i].ID == id {
			r.inv.Roots[i].Visible = visible
		}
	}
}

// The write a person approves must be identical when the same program runs
// again and different when any saved fact differs.
func TestStagedApprovalIdentity(t *testing.T) {
	const seed = "CREATE TABLE t(id INTEGER PRIMARY KEY, at DATETIME, v); INSERT INTO t VALUES(1,'2024-01-01',x'80'),(2,'',0);"
	digest := func(t *testing.T, operation string, stmts ...string) string {
		hs := newPublishRoots(t, "root-A", "root-B")
		hs[0].seed(t, seed)
		hs[1].seed(t, "CREATE TABLE facts(v); INSERT INTO facts VALUES(x'81')")
		st := stagePeer(t, hs[0], hs[1], stmts...)
		var got string
		_, err := shell.PreflightStaged(t.Context(), hs[0].publishRequest(st, operation, func(_ context.Context, w shell.Write) error {
			if !w.Destructive {
				t.Error("replacing a saved value needs no approval")
			}
			got = w.Digest
			return nil
		}))
		testutil.FailErr(t, "preflight", err)
		return got
	}
	base := "UPDATE t SET v=x'81' WHERE id=1"
	want := digest(t, "first", base)
	if got := digest(t, "second", base); got != want {
		t.Fatalf("a retry of the same change asks for a different approval")
	}
	for name, stmts := range map[string][]string{
		"another byte":          {"UPDATE t SET v=x'82' WHERE id=1"},
		"text instead of blob":  {"UPDATE t SET v=CAST(x'81' AS TEXT) WHERE id=1"},
		"another row":           {"UPDATE t SET v=x'81' WHERE id=2"},
		"another row identity":  {base, "UPDATE t SET id=3 WHERE id=2"},
		"same date, other text": {base, "UPDATE t SET at='2024-01-01 00:00:00' WHERE id=1"},
		"real instead of int":   {base, "UPDATE t SET v=0.0 WHERE id=2"},
		"value from a peer":     {"UPDATE t SET v=(SELECT v FROM peer.facts) WHERE id=1"},
		"an added index":        {base, "CREATE INDEX i ON t(v)"},
	} {
		if got := digest(t, "first", stmts...); got == want {
			t.Errorf("%s reuses the approval of another change", name)
		}
	}
}

// Both routes ask for approval exactly when saved rows or columns are lost.
func TestStagedApprovalBoundaryMatchesShell(t *testing.T) {
	const seed = "CREATE TABLE t(id INTEGER PRIMARY KEY, v TEXT, w); INSERT INTO t VALUES(1,'a',1),(2,'b',2); CREATE TABLE empty(n); CREATE VIEW seen AS SELECT v FROM t; CREATE INDEX by_v ON t(v); CREATE TRIGGER touch AFTER UPDATE ON empty BEGIN SELECT 1; END;"
	for _, stmt := range []string{
		"INSERT INTO t VALUES(3,'c',3)",
		"INSERT INTO empty VALUES(1)",
		"UPDATE t SET v='z' WHERE id=1",
		"DELETE FROM t WHERE id=1",
		"REPLACE INTO t VALUES(1,'z',9)",
		"DROP TABLE t",
		"DROP TABLE empty",
		"DROP VIEW seen",
		"DROP INDEX by_v",
		"DROP TRIGGER touch",
		"CREATE TABLE made AS SELECT * FROM t",
		"ALTER TABLE t ADD COLUMN extra",
		"ALTER TABLE t DROP COLUMN w",
		"ALTER TABLE t RENAME COLUMN v TO x",
		"ALTER TABLE t RENAME TO moved",
	} {
		t.Run(stmt, func(t *testing.T) {
			var decided []bool
			record := func(_ context.Context, w shell.Write) error {
				decided = append(decided, w.Destructive)
				return nil
			}
			direct := newPublishHarness(t, seed)
			res, err := shell.Run(t.Context(), shell.Invocation{Args: []string{direct.operand, stmt}, Broker: direct.broker, Budget: direct.budget, OperationID: "direct", AdmitWrite: record})
			if err != nil || res.Status != 0 {
				t.Fatalf("shell route: %+v %v", res, err)
			}
			staged := newPublishHarness(t, seed)
			st := staged.stageAndRun(t, stmt)
			if _, _, err := publishStaged(t.Context(), staged.publishRequest(st, "staged", record)); err != nil {
				t.Fatalf("staged route: %v", err)
			}
			if len(decided) != 2 || decided[0] != decided[1] {
				t.Fatalf("approval needed by shell and staged route: %v", decided)
			}
			assertReopenedMatchesStaged(t, st.Path(), direct.committed)
			assertReopenedMatchesStaged(t, st.Path(), staged.committed)
		})
	}
}
