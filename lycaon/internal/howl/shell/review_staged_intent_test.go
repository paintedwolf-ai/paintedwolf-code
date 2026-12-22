package shell_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/schema"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

// committedIntentState captures the exact schema presence, DDL, and row count
// of a declared intent relation in a committed destination database using
// sqlite_schema rather than inferring absence from a failed SQL query.
type committedIntentState struct {
	exists bool
	ddl    string
	rows   int
}

type stagedIntentFixture struct {
	intent schema.Object
	seed   string
}

func loadDeclaredIntents(t *testing.T) []schema.Object {
	t.Helper()
	objects, err := schema.Objects()
	testutil.FailErr(t, "schema objects", err)
	var intents []schema.Object
	for _, obj := range objects {
		if obj.Kind == schema.Intent {
			intents = append(intents, obj)
		}
	}
	if len(intents) == 0 {
		t.Fatal("expected at least one declared intent table in howl/schema")
	}
	return intents
}

func observeCommittedIntentState(t *testing.T, dbPath, tableName string) committedIntentState {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open committed db", err)
	defer func() { _ = db.Close() }()

	rows, err := db.Query("SELECT name, sql FROM main.sqlite_schema WHERE type='table'")
	testutil.FailErr(t, "inspect sqlite_schema for "+tableName, err)
	defer func() { _ = rows.Close() }()

	targetFold := schema.Fold(tableName)
	var matchedName, matchedDDL string
	found := false
	for rows.Next() {
		var name string
		var ddl sql.NullString
		testutil.FailErr(t, "scan sqlite_schema row", rows.Scan(&name, &ddl))
		if schema.Fold(name) == targetFold {
			matchedName = name
			matchedDDL = ddl.String
			found = true
			break
		}
	}
	testutil.FailErr(t, "iterate sqlite_schema for "+tableName, rows.Err())
	if !found {
		return committedIntentState{exists: false}
	}

	var count int
	quoted := `"` + strings.ReplaceAll(matchedName, `"`, `""`) + `"`
	testutil.FailErr(t, "count committed rows for "+matchedName, db.QueryRow("SELECT count(*) FROM main."+quoted).Scan(&count))
	return committedIntentState{exists: true, ddl: matchedDDL, rows: count}
}

func assertCommittedIntentUnchanged(t *testing.T, dbPath, tableName string, before committedIntentState) {
	t.Helper()
	after := observeCommittedIntentState(t, dbPath, tableName)
	if after != before {
		t.Fatalf("committed intent state for %s changed during staged publication: before=%+v after=%+v", tableName, before, after)
	}
}

func (f stagedIntentFixture) injectRowAs(t *testing.T, dbPath, tableName string) {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	testutil.FailErr(t, "open staged db", err)
	defer func() { _ = db.Close() }()
	createSQL := strings.Replace(f.intent.SQL, "CREATE TABLE "+f.intent.Name, "CREATE TABLE IF NOT EXISTS "+tableName, 1)
	_, err = db.Exec(createSQL)
	testutil.FailErr(t, "ensure intent table "+tableName, err)
	vals := make([]string, len(f.intent.Columns))
	for i := range vals {
		vals[i] = fmt.Sprintf("'v%d'", i)
	}
	_, err = db.Exec(fmt.Sprintf("INSERT INTO %s VALUES(%s)", tableName, strings.Join(vals, ",")))
	testutil.FailErr(t, "inject intent row "+tableName, err)
}

func (f stagedIntentFixture) verifyEmptyForIntent(t *testing.T, tableName, opPrefix string) {
	t.Helper()
	h := newPublishHarness(t, f.seed)
	before := observeCommittedIntentState(t, h.committed, f.intent.Name)
	st, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage "+opPrefix, err)
	defer func() { _ = st.Close() }()
	f.injectRowAs(t, st.Path(), tableName)
	prep, err := shell.PreflightStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: opPrefix + "-" + f.intent.Name},
		Stage:      st,
	})
	testutil.FailErr(t, "preflight "+opPrefix, err)
	if !prep.Empty {
		t.Fatalf("%s staged DB for %s entered review: objects=%v", opPrefix, tableName, prep.Summary.AllObjects())
	}
	assertCommittedIntentUnchanged(t, h.committed, f.intent.Name, before)
}

func (f stagedIntentFixture) verifyMixedOrdinaryEdit(t *testing.T) {
	t.Helper()
	runMixed := func(withReq bool) string {
		h := newPublishHarness(t, f.seed)
		before := observeCommittedIntentState(t, h.committed, f.intent.Name)
		st, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage mixed", err)
		defer func() { _ = st.Close() }()
		execStagedSQL(t, h, st, "INSERT INTO items VALUES(1, 'plain')")
		if withReq {
			f.injectRowAs(t, st.Path(), f.intent.Name)
		}
		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "mixed-" + f.intent.Name,
				AdmitWrite: func(context.Context, shell.Write) error { return nil },
			},
			Stage: st,
		}
		prep, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight mixed", err)
		if prep.Empty {
			t.Fatalf("ordinary table items unexpectedly treated as empty (withReq=%v)", withReq)
		}
		if objs := prep.Summary.AllObjects(); len(objs) != 1 || objs[0] != "items" {
			t.Fatalf("mixed objects for %s (withReq=%v) = %v, want [items]", f.intent.Name, withReq, objs)
		}
		_, _, err = shell.CommitStaged(t.Context(), req, prep)
		testutil.FailErr(t, "commit mixed", err)
		if got := countRows(t, h.committed, "items"); got != 1 {
			t.Fatalf("committed items rows = %d, want 1", got)
		}
		assertCommittedIntentUnchanged(t, h.committed, f.intent.Name, before)
		return prep.Summary.Digest
	}
	if plain, mixed := runMixed(false), runMixed(true); plain != mixed {
		t.Fatalf("intent row in %s altered changeset digest: plain=%q mixed=%q", f.intent.Name, plain, mixed)
	}
}

func (f stagedIntentFixture) verifyQuotedLookalike(t *testing.T, precreateEmptyIntent bool) {
	t.Helper()
	lookalike := " " + f.intent.Name + " "
	quoted := `"` + lookalike + `"`
	seed := f.seed
	if precreateEmptyIntent {
		seed += "; " + f.intent.SQL
	}

	runLookalike := func(withGenuine bool) string {
		h := newPublishHarness(t, seed)
		before := observeCommittedIntentState(t, h.committed, f.intent.Name)
		if before.exists != precreateEmptyIntent || before.rows != 0 {
			t.Fatalf("unexpected pre-stage intent state for %s: %+v (want exists=%v rows=0)", f.intent.Name, before, precreateEmptyIntent)
		}
		st, err := h.stager.Stage(t.Context(), h.operand)
		testutil.FailErr(t, "stage lookalike", err)
		defer func() { _ = st.Close() }()
		execStagedSQL(t, h, st, fmt.Sprintf("CREATE TABLE %s(id INTEGER PRIMARY KEY, body TEXT)", quoted))
		execStagedSQL(t, h, st, fmt.Sprintf("INSERT INTO %s VALUES(1, 'ordinary-%s')", quoted, f.intent.Name))
		if withGenuine {
			f.injectRowAs(t, st.Path(), f.intent.Name)
		}
		req := shell.PublishStagedRequest{
			Invocation: shell.Invocation{
				Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "lookalike-" + f.intent.Name,
				AdmitWrite: func(context.Context, shell.Write) error { return nil },
			},
			Stage: st,
		}
		prep, err := shell.PreflightStaged(t.Context(), req)
		testutil.FailErr(t, "preflight lookalike", err)
		if prep.Empty {
			t.Fatalf("quoted lookalike %q was wrongly excluded as intent (withGenuine=%v)", lookalike, withGenuine)
		}
		if objs := prep.Summary.AllObjects(); len(objs) != 1 || objs[0] != lookalike {
			t.Fatalf("lookalike objects (withGenuine=%v) = %q, want [%q]", withGenuine, objs, lookalike)
		}
		if prep.Summary.ResultingRows[lookalike] != 1 {
			t.Fatalf("lookalike resulting rows = %d, want 1", prep.Summary.ResultingRows[lookalike])
		}
		_, _, err = shell.CommitStaged(t.Context(), req, prep)
		testutil.FailErr(t, "commit lookalike", err)

		db, err := sql.Open("sqlite", h.committed)
		testutil.FailErr(t, "open committed db", err)
		defer func() { _ = db.Close() }()
		var body string
		testutil.FailErr(t, "query committed lookalike", db.QueryRow("SELECT body FROM "+quoted+" WHERE id=1").Scan(&body))
		if body != "ordinary-"+f.intent.Name {
			t.Fatalf("committed lookalike body = %q, want %q", body, "ordinary-"+f.intent.Name)
		}
		assertCommittedIntentUnchanged(t, h.committed, f.intent.Name, before)
		return prep.Summary.Digest
	}

	if isolated, mixed := runLookalike(false), runLookalike(true); isolated != mixed {
		t.Fatalf("genuine intent row altered lookalike digest: isolated=%q mixed=%q", isolated, mixed)
	}
}

func (f stagedIntentFixture) verifyTriggerRefused(t *testing.T) {
	t.Helper()
	h := newPublishHarness(t, f.seed)
	stage, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage trigger", err)
	defer func() { _ = stage.Close() }()
	sb := stageOnlyBroker{Broker: h.broker, operand: h.operand, stage: stage}
	r, err := shell.OpenStaged(t.Context(), shell.Invocation{
		Args: []string{h.operand}, Broker: sb, Budget: h.budget,
	})
	testutil.FailErr(t, "open staged", err)
	defer func() { _ = r.Close() }()
	vals := make([]string, len(f.intent.Columns))
	for i := range vals {
		vals[i] = "'v'"
	}
	trigSQL := fmt.Sprintf("CREATE TRIGGER bad_req AFTER INSERT ON items BEGIN INSERT INTO %s VALUES(%s); END", f.intent.Name, strings.Join(vals, ","))
	_, err = r.Execute(trigSQL, shell.Parameters{})
	if err == nil {
		_, err = r.Execute("INSERT INTO items VALUES(1, 'trigger_fire')", shell.Parameters{})
	}
	if err == nil {
		t.Fatalf("trigger writing %s was unexpectedly allowed", f.intent.Name)
	}
}

// TestStagedReviewIntentIsolation verifies typed intent isolation across
// schema classification, staging, review, and publication from the single
// howl/schema intent inventory: request-only and uppercase variants stay
// excluded, mixed ordinary edits and quoted whitespace lookalikes publish with
// invariant digests while leaving destination intent state unchanged (both when
// absent by design and when pre-existing empty), and triggers writing declared
// intent relations are refused.
func TestStagedReviewIntentIsolation(t *testing.T) {
	const seed = "CREATE TABLE items(id INTEGER PRIMARY KEY, name TEXT)"
	for _, intentObj := range loadDeclaredIntents(t) {
		f := stagedIntentFixture{intent: intentObj, seed: seed}
		t.Run(intentObj.Name, func(t *testing.T) {
			t.Run("request_only", func(t *testing.T) {
				f.verifyEmptyForIntent(t, intentObj.Name, "req-only")
			})
			t.Run("uppercase_variant", func(t *testing.T) {
				f.verifyEmptyForIntent(t, strings.ToUpper(intentObj.Name), "upper")
			})
			t.Run("mixed_ordinary_table", func(t *testing.T) {
				f.verifyMixedOrdinaryEdit(t)
			})
			t.Run("quoted_lookalike_absent_intent", func(t *testing.T) {
				f.verifyQuotedLookalike(t, false)
			})
			t.Run("quoted_lookalike_existing_empty_intent", func(t *testing.T) {
				f.verifyQuotedLookalike(t, true)
			})
			t.Run("trigger_refused", func(t *testing.T) {
				f.verifyTriggerRefused(t)
			})
		})
	}
}
