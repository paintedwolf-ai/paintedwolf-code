package shell_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

type publishRegistry struct {
	sync.Mutex
	inv workspace.Inventory
}

func (r *publishRegistry) WithInventory(_ context.Context, fn func(workspace.Inventory) error) error {
	r.Lock()
	defer r.Unlock()
	return fn(r.inv)
}

type noopSource struct{}

func (*noopSource) Close() error { return nil }
func (*noopSource) Load(context.Context, []string) (relation.Snapshot, error) {
	return relation.Snapshot{ID: "snap-1"}, nil
}
func (*noopSource) Reserve(context.Context, string, int64) (func(), error) { return func() {}, nil }

type publishHarness struct {
	registry  *publishRegistry
	frame     *workspace.Frame
	key       string
	private   string
	dir       string
	broker    shell.Broker
	stager    shell.Stager
	budget    relation.Budget
	operand   string
	committed string
}

func newPublishHarness(t *testing.T, seed string) *publishHarness {
	t.Helper()
	h := newPublishRoots(t, "root-A")[0]
	h.seed(t, seed)
	return h
}

// newPublishRoots gives one session a database per root over one directory.
func newPublishRoots(t *testing.T, ids ...string) []*publishHarness {
	t.Helper()
	private, dir := t.TempDir(), t.TempDir()
	reg := &publishRegistry{inv: workspace.Inventory{Scope: workspace.Scope{Project: "proj", Session: "sess", Actor: "coordinator"}}}
	for _, id := range ids {
		reg.inv.Roots = append(reg.inv.Roots, workspace.Root{ID: id, Label: id, Authority: "v1", Visible: true})
	}
	d := workspace.NewDirectory(private, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close directory", d.Close()) })
	frame, err := d.Capture(t.Context(), reg, reg.inv.Scope)
	testutil.FailErr(t, "capture", err)
	b, err := frame.StoredBroker(dir, true, func(context.Context, string, string) (relation.Source, io.Closer, error) {
		s := &noopSource{}
		return s, s, nil
	})
	testutil.FailErr(t, "broker", err)
	hs := make([]*publishHarness, len(ids))
	for _, e := range frame.Entries() {
		hs[slices.Index(ids, e.RootID())] = &publishHarness{
			registry:  reg,
			frame:     frame,
			key:       e.Key,
			private:   private,
			dir:       dir,
			broker:    b,
			stager:    b.(shell.Stager),
			budget:    &noopSource{},
			operand:   filepath.Join(dir, e.Name),
			committed: filepath.Join(private, e.Key+".sqlite"),
		}
	}
	return hs
}

func (h *publishHarness) seed(t *testing.T, sqlText string) {
	t.Helper()
	if sqlText == "" {
		return
	}
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:        []string{h.operand, sqlText},
		Broker:      h.broker,
		Budget:      h.budget,
		OperationID: "seed-" + h.key,
		AdmitWrite:  func(context.Context, shell.Write) error { return nil },
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("seed failed: res=%+v err=%v", res, err)
	}
}

func (h *publishHarness) stageAndRun(t *testing.T, stmts ...string) shell.Staging {
	t.Helper()
	st, err := h.stager.Stage(t.Context(), h.operand)
	testutil.FailErr(t, "stage", err)
	t.Cleanup(func() { _ = st.Close() })
	sb := stageOnlyBroker{Broker: h.broker, operand: h.operand, stage: st}
	r, err := shell.OpenStaged(t.Context(), shell.Invocation{
		Args:   []string{h.operand},
		Broker: sb,
		Budget: h.budget,
	})
	testutil.FailErr(t, "open staged", err)
	for _, stmt := range stmts {
		switch strings.ToUpper(strings.TrimSpace(stmt)) {
		case "COMMIT":
			testutil.FailErr(t, "commit", r.Commit())
		case "ROLLBACK":
			testutil.FailErr(t, "rollback", r.Rollback())
		default:
			c, err := r.Execute(stmt, shell.Parameters{})
			testutil.FailErr(t, "execute "+stmt, err)
			testutil.FailErr(t, "close cursor", c.Close())
		}
	}
	testutil.FailErr(t, "close reader", r.Close())
	return st
}

type stageOnlyBroker struct {
	shell.Broker
	operand string
	stage   shell.Staging
}

func (b stageOnlyBroker) Open(ctx context.Context, operand string, readonly bool) (*shell.Lease, error) {
	if !readonly && operand == b.operand {
		return b.stage.Lease(ctx)
	}
	return b.Broker.Open(ctx, operand, readonly)
}

func (h *publishHarness) queryScalar(t *testing.T, sqlText string) any {
	t.Helper()
	db, err := sql.Open("sqlite", h.committed)
	testutil.FailErr(t, "open committed", err)
	defer func() { _ = db.Close() }()
	var v any
	testutil.FailErr(t, "query "+sqlText, db.QueryRowContext(t.Context(), sqlText).Scan(&v))
	return v
}

func (h *publishHarness) generation(t *testing.T) int64 {
	t.Helper()
	return h.queryScalar(t, "SELECT generation FROM howl_owner WHERE id=1").(int64)
}

// assertReopenedMatchesStaged is the independent SQLite oracle: it opens both
// the staged image and the reopened committed destination directly and checks
// schema, row contents, foreign-key integrity, and sqlite_sequence equality.
func assertReopenedMatchesStaged(t *testing.T, stagedPath, committedPath string) {
	t.Helper()
	sdb, err := sql.Open("sqlite", stagedPath+"?mode=ro")
	testutil.FailErr(t, "open staged", err)
	defer func() { _ = sdb.Close() }()
	cdb, err := sql.Open("sqlite", committedPath+"?mode=ro")
	testutil.FailErr(t, "open committed", err)
	defer func() { _ = cdb.Close() }()

	readUserSchema := func(db *sql.DB) []string {
		rows, err := db.QueryContext(t.Context(), "SELECT type,name,tbl_name,coalesce(sql,'') FROM sqlite_schema WHERE name NOT LIKE 'howl_%' AND name NOT LIKE 'sqlite_%' AND tbl_name NOT LIKE 'howl_%' AND sql IS NOT NULL ORDER BY type,name")
		testutil.FailErr(t, "schema query", err)
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var typ, name, tbl, ddl string
			testutil.FailErr(t, "schema scan", rows.Scan(&typ, &name, &tbl, &ddl))
			out = append(out, typ+"|"+name+"|"+tbl+"|"+ddl)
		}
		testutil.FailErr(t, "schema rows", rows.Err())
		return out
	}
	sSchema, cSchema := readUserSchema(sdb), readUserSchema(cdb)
	if !slices.Equal(sSchema, cSchema) {
		t.Fatalf("schema mismatch:\nstaged:    %v\ncommitted: %v", sSchema, cSchema)
	}

	// Check every user table's rows and sqlite_sequence.
	rows, err := sdb.QueryContext(t.Context(), "SELECT name FROM sqlite_schema WHERE type='table' AND name NOT LIKE 'howl_%' AND name NOT LIKE 'sqlite_%' AND sql NOT LIKE 'CREATE VIRTUAL TABLE%' ORDER BY name")
	testutil.FailErr(t, "list tables", err)
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var name string
		testutil.FailErr(t, "scan table", rows.Scan(&name))
		tables = append(tables, name)
	}
	testutil.FailErr(t, "list tables err", rows.Err())

	for _, tbl := range tables {
		sRows := dumpTableRows(t, sdb, tbl)
		cRows := dumpTableRows(t, cdb, tbl)
		if !slices.Equal(sRows, cRows) {
			t.Fatalf("table %s row mismatch:\nstaged:    %v\ncommitted: %v", tbl, sRows, cRows)
		}
	}

	readSeq := func(db *sql.DB) map[string]int64 {
		var exists bool
		testutil.FailErr(t, "seq exists", db.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='sqlite_sequence')").Scan(&exists))
		out := map[string]int64{}
		if !exists {
			return out
		}
		r, err := db.QueryContext(t.Context(), "SELECT name, seq FROM sqlite_sequence WHERE name NOT LIKE 'howl_%'")
		testutil.FailErr(t, "seq query", err)
		defer func() { _ = r.Close() }()
		for r.Next() {
			var n string
			var v int64
			testutil.FailErr(t, "seq scan", r.Scan(&n, &v))
			out[n] = v
		}
		testutil.FailErr(t, "seq rows", r.Err())
		return out
	}
	sSeq, cSeq := readSeq(sdb), readSeq(cdb)
	if len(sSeq) != len(cSeq) {
		t.Fatalf("sqlite_sequence length mismatch: staged=%v committed=%v", sSeq, cSeq)
	}
	for k, sv := range sSeq {
		if cv, ok := cSeq[k]; !ok || cv != sv {
			t.Fatalf("sqlite_sequence[%s] mismatch: staged=%d committed=%d (ok=%t)", k, sv, cv, ok)
		}
	}

	var fkBad bool
	testutil.FailErr(t, "fk check", cdb.QueryRowContext(t.Context(), "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&fkBad))
	if fkBad {
		t.Fatal("committed destination failed pragma_foreign_key_check")
	}
}

func dumpTableRows(t *testing.T, db *sql.DB, tbl string) []string {
	t.Helper()
	cols, err := db.QueryContext(t.Context(), "SELECT name FROM pragma_table_xinfo(?)", tbl)
	testutil.FailErr(t, "columns "+tbl, err)
	defer func() { _ = cols.Close() }()
	var parts []string
	for cols.Next() {
		var name string
		testutil.FailErr(t, "column "+tbl, cols.Scan(&name))
		q := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		// SQLite states the storage class and exact bytes itself.
		parts = append(parts, "typeof("+q+")||':'||hex("+q+")||':'||quote("+q+")")
	}
	testutil.FailErr(t, "columns "+tbl, cols.Err())
	rows, err := db.QueryContext(t.Context(), "SELECT "+strings.Join(parts, "||'|'||")+` FROM "`+tbl+`"`)
	testutil.FailErr(t, "dump "+tbl, err)
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var row string
		testutil.FailErr(t, "scan "+tbl, rows.Scan(&row))
		out = append(out, row)
	}
	testutil.FailErr(t, "dump "+tbl+" rows", rows.Err())
	slices.Sort(out)
	return out
}

// TestPublishStagedReopenedStateGenerator ranges over supported SQLite change-set
// shapes (insert/delete, rollback, sequence-only, AUTOINCREMENT drop+recreate,
// keyless tables, generated columns, foreign keys, shadowed rowid) and proves
// reopened destination equals staged image in contents, constraints, and next key.
func publishStaged(ctx context.Context, req shell.PublishStagedRequest) (shell.Result, shell.StagedChangeSummary, error) {
	prepared, err := shell.PreflightStaged(ctx, req)
	if err != nil {
		var summary shell.StagedChangeSummary
		if prepared != nil {
			summary = prepared.Summary
		}
		return shell.Result{Status: 1}, summary, err
	}
	return shell.CommitStaged(ctx, req, prepared)
}

func TestPublishStagedReopenedStateGenerator(t *testing.T) {
	cases := []struct {
		name      string
		seed      string
		stmts     []string
		nextKeyOf string
		wantKey   int64
	}{
		{
			name: "insert_update_delete",
			seed: "CREATE TABLE items(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO items VALUES(1,'a'),(2,'b')",
			stmts: []string{
				"INSERT INTO items VALUES(3,'c')",
				"UPDATE items SET v='bb' WHERE id=2",
				"DELETE FROM items WHERE id=1",
				"COMMIT",
			},
		},
		{
			name: "sequence_only_change",
			seed: "CREATE TABLE seq_t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT); INSERT INTO seq_t(v) VALUES('a'); DELETE FROM seq_t WHERE id=1",
			stmts: []string{
				"INSERT INTO seq_t(v) VALUES('b')",
				"DELETE FROM seq_t WHERE v='b'",
				"COMMIT",
			},
			nextKeyOf: "seq_t",
			wantKey:   3,
		},
		{
			name: "autoincrement_drop_and_recreate_lower_incarnation",
			seed: "CREATE TABLE inc_t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT); INSERT INTO inc_t(v) VALUES('a'),('b'),('c'),('d'),('e')",
			stmts: []string{
				"DROP TABLE inc_t",
				"CREATE TABLE inc_t(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)",
				"INSERT INTO inc_t(v) VALUES('fresh')",
				"COMMIT",
			},
			nextKeyOf: "inc_t",
			wantKey:   2,
		},
		{
			name: "keyless_table_by_rowid",
			seed: "CREATE TABLE keyless(a TEXT, b INTEGER); INSERT INTO keyless VALUES('x',1),('y',2)",
			stmts: []string{
				"INSERT INTO keyless VALUES('z',3)",
				"DELETE FROM keyless WHERE a='x'",
				"COMMIT",
			},
		},
		{
			name: "generated_columns",
			seed: "CREATE TABLE gen_t(id INTEGER PRIMARY KEY, x INTEGER, doubled INTEGER GENERATED ALWAYS AS (x*2) STORED)",
			stmts: []string{
				"INSERT INTO gen_t(id, x) VALUES(1, 10),(2, 20)",
				"COMMIT",
			},
		},
		{
			name: "foreign_keys_and_shadowed_rowid",
			seed: "CREATE TABLE parent(id INTEGER PRIMARY KEY); INSERT INTO parent VALUES(1); CREATE TABLE child(rowid TEXT, pid INTEGER REFERENCES parent(id))",
			stmts: []string{
				"INSERT INTO parent VALUES(2)",
				"INSERT INTO child(rowid, pid) VALUES('r1', 1),('r2', 2)",
				"COMMIT",
			},
		},
		{
			name:  "invalid_utf8_bytes_change",
			seed:  "CREATE TABLE raw(id INTEGER PRIMARY KEY, v); INSERT INTO raw VALUES(1,x'80'),(2,CAST(x'80' AS TEXT))",
			stmts: []string{"UPDATE raw SET v=x'81' WHERE id=1", "UPDATE raw SET v=CAST(x'81' AS TEXT) WHERE id=2"},
		},
		{
			name:  "storage_class_change",
			seed:  "CREATE TABLE raw(id INTEGER PRIMARY KEY, v); INSERT INTO raw VALUES(1,1),(2,'2'),(3,x'33')",
			stmts: []string{"UPDATE raw SET v=1.0 WHERE id=1", "UPDATE raw SET v=2 WHERE id=2", "UPDATE raw SET v='3' WHERE id=3"},
		},
		{
			name:  "declared_dates_keep_their_text",
			seed:  "CREATE TABLE seen(id INTEGER PRIMARY KEY, at DATETIME, ok BOOLEAN); INSERT INTO seen VALUES(1,'2024-01-01',1)",
			stmts: []string{"UPDATE seen SET at='2024-01-01 00:00:00', ok=2 WHERE id=1", "INSERT INTO seen VALUES(2,1700000000,'yes')"},
		},
		{
			name:  "rows_recorded_under_a_temporary_column",
			seed:  "CREATE TABLE items(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO items VALUES(1,'a')",
			stmts: []string{"ALTER TABLE items ADD COLUMN extra", "INSERT INTO items VALUES(2,'b',1)", "ALTER TABLE items DROP COLUMN extra"},
		},
		{
			name:  "own_table_trigger_runs_once",
			seed:  "CREATE TABLE log(id INTEGER PRIMARY KEY, n INTEGER); INSERT INTO log VALUES(1,0); CREATE TRIGGER bump AFTER INSERT ON log BEGIN UPDATE log SET n=n+1; END",
			stmts: []string{"INSERT INTO log VALUES(2,10)"},
		},
		{
			name:  "trigger_effect_on_another_table_undone",
			seed:  "CREATE TABLE src(n INTEGER); CREATE TABLE audit(n INTEGER); CREATE TRIGGER note AFTER INSERT ON src BEGIN INSERT INTO audit VALUES(new.n); END",
			stmts: []string{"INSERT INTO src VALUES(1)", "DELETE FROM audit"},
		},
		{
			name:  "unique_index_removed_before_duplicates",
			seed:  "CREATE TABLE tags(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO tags VALUES(1,'a'); CREATE UNIQUE INDEX one ON tags(v)",
			stmts: []string{"DROP INDEX one", "INSERT INTO tags VALUES(2,'a')"},
		},
		{
			name:      "new_table_keeps_a_deleted_tail_key",
			seed:      "CREATE TABLE other(n)",
			stmts:     []string{"CREATE TABLE keyed(id INTEGER PRIMARY KEY AUTOINCREMENT, v TEXT)", "INSERT INTO keyed(v) VALUES('a'),('b'),('c')", "DELETE FROM keyed WHERE id>1"},
			nextKeyOf: "keyed",
			wantKey:   4,
		},
		{
			name:  "renamed_table_and_column",
			seed:  "CREATE TABLE old(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO old VALUES(7,'a'); CREATE INDEX by_v ON old(v)",
			stmts: []string{"ALTER TABLE old RENAME TO fresh", "ALTER TABLE fresh RENAME COLUMN v TO w"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newPublishHarness(t, tc.seed)
			beforeGen := h.generation(t)
			st := h.stageAndRun(t, tc.stmts...)

			res, _, err := publishStaged(t.Context(), shell.PublishStagedRequest{
				Invocation: shell.Invocation{
					Args:        []string{h.operand},
					Broker:      h.broker,
					Budget:      h.budget,
					OperationID: "pub-" + tc.name,
					AdmitWrite:  func(context.Context, shell.Write) error { return nil },
				},
				Stage: st,
			})
			testutil.FailErr(t, "publish staged", err)
			if len(res.Commits) != 1 || h.generation(t) != beforeGen+1 {
				t.Fatalf("expected 1 commit and gen=%d, got commits=%+v gen=%d", beforeGen+1, res.Commits, h.generation(t))
			}
			assertReopenedMatchesStaged(t, st.Path(), h.committed)

			if tc.nextKeyOf != "" {
				// Verify next generated key on the reopened destination!
				db, err := sql.Open("sqlite", h.committed)
				testutil.FailErr(t, "reopen committed", err)
				defer func() { _ = db.Close() }()
				r, err := db.ExecContext(t.Context(), "INSERT INTO "+tc.nextKeyOf+"(v) VALUES('probe')")
				testutil.FailErr(t, "probe insert", err)
				gotID, err := r.LastInsertId()
				testutil.FailErr(t, "last insert id", err)
				if gotID != tc.wantKey {
					t.Fatalf("next generated key for %s: got %d, want %d", tc.nextKeyOf, gotID, tc.wantKey)
				}
			}
		})
	}
}

// TestUnsupportedShapeCatalogRefusesAtPreflight ranges over EVERY entry in
// shell.UnsupportedShapeCatalog() and proves each is refused at preflight with
// COMMAND_DATABASE_SHAPE_UNSUPPORTED, its closed reason, and the object name,
// publishing nothing and leaving generation unchanged.
func TestUnsupportedShapeCatalogRefusesAtPreflight(t *testing.T) {
	catalog := shell.UnsupportedShapeCatalog()
	if len(catalog) == 0 {
		t.Fatal("empty unsupported shape catalog")
	}
	fixtures := map[shell.UnsupportedShapeReason][]struct {
		name       string
		seed       string
		stmts      []string
		stagedSQL  string
		wantObject string
	}{
		shell.ShapeNullableKey: {
			{
				name: "single_column_text_pk_two_null_rows",
				seed: "CREATE TABLE t_null_pk(k TEXT PRIMARY KEY, v TEXT)",
				stmts: []string{
					"INSERT INTO t_null_pk VALUES(NULL, 'a'), (NULL, 'b')",
					"COMMIT",
				},
				wantObject: "t_null_pk",
			},
			{
				name: "composite_nullable_pk_duplicate_null_keys",
				seed: "CREATE TABLE t_comp_pk(a INTEGER, b TEXT, v TEXT, PRIMARY KEY(a, b))",
				stmts: []string{
					"INSERT INTO t_comp_pk VALUES(1, NULL, 'x'), (1, NULL, 'y')",
					"COMMIT",
				},
				wantObject: "t_comp_pk",
			},
		},
		shell.ShapeWithoutRowIDSchemaChange: {
			{
				name: "without_rowid_alter_add_column",
				seed: "CREATE TABLE wr_t(k TEXT PRIMARY KEY, v TEXT) WITHOUT ROWID; INSERT INTO wr_t VALUES('a','1')",
				stmts: []string{
					"ALTER TABLE wr_t ADD COLUMN extra INTEGER DEFAULT 0",
					"COMMIT",
				},
				wantObject: "wr_t",
			},
		},
		shell.ShapeCrossTableTrigger: {
			{
				name: "trigger_on_changed_table_writes_other_table",
				seed: "CREATE TABLE src_t(id INTEGER PRIMARY KEY, v TEXT); CREATE TABLE audit_t(msg TEXT)",
				stmts: []string{
					"INSERT INTO src_t VALUES(1, 'hello')",
					"COMMIT",
				},
				stagedSQL:  "CREATE TRIGGER tr_audit AFTER INSERT ON src_t BEGIN INSERT INTO audit_t VALUES(NEW.v); END",
				wantObject: "src_t",
			},
		},
	}

	for _, spec := range catalog {
		cases := fixtures[spec.Reason]
		if len(cases) == 0 {
			t.Fatalf("catalog reason %q has no test fixtures", spec.Reason)
		}
		for _, tc := range cases {
			t.Run(string(spec.Reason)+"/"+tc.name, func(t *testing.T) {
				h := newPublishHarness(t, tc.seed)
				beforeGen := h.generation(t)
				st := h.stageAndRun(t, tc.stmts...)
				if tc.stagedSQL != "" {
					sdb, err := sql.Open("sqlite", st.Path())
					testutil.FailErr(t, "open staged for trigger", err)
					_, err = sdb.ExecContext(t.Context(), tc.stagedSQL)
					_ = sdb.Close()
					testutil.FailErr(t, "install staged trigger", err)
				}

				_, _, err := publishStaged(t.Context(), shell.PublishStagedRequest{
					Invocation: shell.Invocation{
						Args:        []string{h.operand},
						Broker:      h.broker,
						Budget:      h.budget,
						OperationID: "unsup-" + tc.name,
						AdmitWrite:  func(context.Context, shell.Write) error { return nil },
					},
					Stage: st,
				})
				var shapeErr *shell.UnsupportedShapeError
				if !errors.As(err, &shapeErr) {
					t.Fatalf("expected UnsupportedShapeError, got %v", err)
				}
				if shapeErr.Code != shell.CodeShapeUnsupported {
					t.Fatalf("code=%q want %q", shapeErr.Code, shell.CodeShapeUnsupported)
				}
				if shapeErr.Reason != spec.Reason {
					t.Fatalf("reason=%q want %q", shapeErr.Reason, spec.Reason)
				}
				if !strings.EqualFold(shapeErr.Object, tc.wantObject) {
					t.Fatalf("object=%q want %q", shapeErr.Object, tc.wantObject)
				}
				if h.generation(t) != beforeGen {
					t.Fatalf("generation bumped on refused shape: got %d want %d", h.generation(t), beforeGen)
				}
			})
		}
	}
}

// TestPublishStagedConcurrentConflictRefusesNothingPublished verifies that a
// concurrent write advancing destination generation produces a typed ConflictError
// and publishes nothing.
func TestPublishStagedConcurrentConflictRefusesNothingPublished(t *testing.T) {
	h := newPublishHarness(t, "CREATE TABLE notes(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO notes VALUES(1,'a')")
	st := h.stageAndRun(t, "INSERT INTO notes VALUES(2,'staged')", "COMMIT")

	// Concurrent command write advances generation before staged publication.
	res, err := shell.Run(t.Context(), shell.Invocation{
		Args:        []string{h.operand, "INSERT INTO notes VALUES(99,'concurrent')"},
		Broker:      h.broker,
		Budget:      h.budget,
		OperationID: "concurrent-1",
		AdmitWrite:  func(context.Context, shell.Write) error { return nil },
	})
	if err != nil || res.Status != 0 {
		t.Fatalf("concurrent write failed: res=%+v err=%v", res, err)
	}
	genAfterConcurrent := h.generation(t)

	_, _, err = publishStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args:        []string{h.operand},
			Broker:      h.broker,
			Budget:      h.budget,
			OperationID: "pub-conflict",
			AdmitWrite:  func(context.Context, shell.Write) error { return nil },
		},
		Stage: st,
	})
	var conflictErr *shell.ConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("expected ConflictError, got %v", err)
	}
	if conflictErr.Reason != "stale_generation" {
		t.Fatalf("reason=%q want stale_generation", conflictErr.Reason)
	}
	if h.generation(t) != genAfterConcurrent {
		t.Fatalf("generation changed on conflict: got %d want %d", h.generation(t), genAfterConcurrent)
	}
	if got := h.queryScalar(t, "SELECT count(*) FROM notes").(int64); got != 2 {
		t.Fatalf("staged row leaked into destination: count=%d want 2", got)
	}
}

// TestPublishStagedDestructiveCheckpointAndRestore verifies that a destructive
// staged publication reserves a checkpoint and host-only shell.Restore restores
// the prior table contents.
func TestPublishStagedDestructiveCheckpointAndRestore(t *testing.T) {
	h := newPublishHarness(t, "CREATE TABLE items(id INTEGER PRIMARY KEY, v TEXT); INSERT INTO items VALUES(1,'keep'),(2,'dropme')")
	st := h.stageAndRun(t, "DELETE FROM items WHERE id=2", "COMMIT")

	res, summary, err := publishStaged(t.Context(), shell.PublishStagedRequest{
		Invocation: shell.Invocation{
			Args:        []string{h.operand},
			Broker:      h.broker,
			Budget:      h.budget,
			OperationID: "pub-destructive",
			AdmitWrite:  func(context.Context, shell.Write) error { return nil },
		},
		Stage: st,
	})
	testutil.FailErr(t, "publish destructive", err)
	if !summary.Destructive || len(res.Commits) != 1 {
		t.Fatalf("expected destructive commit: summary=%+v commits=%+v", summary, res.Commits)
	}
	if got := h.queryScalar(t, "SELECT count(*) FROM items").(int64); got != 1 {
		t.Fatalf("expected 1 row after delete, got %d", got)
	}

	// Host-only Restore brings back both rows!
	restoreRes, err := shell.Restore(t.Context(), shell.Invocation{
		Args:        []string{h.operand},
		Broker:      h.broker,
		Budget:      h.budget,
		OperationID: "restore-1",
		AdmitWrite:  func(context.Context, shell.Write) error { return nil },
	}, res.Commits[0].Generation)
	testutil.FailErr(t, "restore", err)
	if len(restoreRes.Commits) != 1 {
		t.Fatalf("expected 1 restore commit, got %+v", restoreRes.Commits)
	}
	if got := h.queryScalar(t, "SELECT count(*) FROM items").(int64); got != 2 {
		t.Fatalf("expected 2 rows after restore, got %d", got)
	}
}

// A program's file changes are saved with its database change whatever their
// size, and come back byte for byte until acknowledged.
func TestOverlayOutboxHoldsAnySize(t *testing.T) {
	for _, size := range []int{0, 1, shell.OverlayOutboxPart, shell.OverlayOutboxPart + 1, 2*shell.OverlayOutboxPart + 7} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			h := newPublishHarness(t, "CREATE TABLE items(id INTEGER PRIMARY KEY)")
			st := h.stageAndRun(t, "INSERT INTO items VALUES(1)")
			payload := make([]byte, size)
			for i := range payload {
				payload[i] = byte('a' + i%7)
			}
			entry := shell.OverlayOutboxEntry{ID: shell.OverlayOutboxPrefix + "one", Payload: payload}
			req := h.publishRequest(st, "one", admitAll)
			req.OverlayOutbox = &entry
			_, _, err := publishStaged(t.Context(), req)
			testutil.FailErr(t, "publish", err)
			in := shell.Invocation{Args: []string{h.operand}, Broker: h.broker, Budget: h.budget, OperationID: "read"}
			got, err := shell.ReadOverlayOutbox(t.Context(), in)
			testutil.FailErr(t, "read outbox", err)
			if len(got) != 1 || got[0].ID != entry.ID || !bytes.Equal(got[0].Payload, payload) {
				t.Fatalf("outbox returned %d entries that differ from the saved one", len(got))
			}
			testutil.FailErr(t, "acknowledge", shell.DeleteOverlayOutbox(t.Context(), in, entry.ID))
			if left := h.queryScalar(t, "SELECT count(*) FROM howl_outbox"); left != int64(0) {
				t.Fatalf("%v outbox rows remain after acknowledgement", left)
			}
		})
	}
}

// A change with more objects than a review can show is a limit, never a
// person's refusal.
func TestOversizedReviewIsALimit(t *testing.T) {
	var seed, drop strings.Builder
	for i := range 65 {
		fmt.Fprintf(&seed, "CREATE TABLE t%d(n); INSERT INTO t%d VALUES(1);", i, i)
		fmt.Fprintf(&drop, "DROP TABLE t%d;", i)
	}
	h := newPublishHarness(t, seed.String())
	st := h.stageAndRun(t, strings.Split(strings.TrimSuffix(drop.String(), ";"), ";")...)
	gate := h.frame.StagedGate("python")
	entry, err := h.frame.Lookup(filepath.Base(h.operand))
	testutil.FailErr(t, "entry", err)
	prepared, err := shell.PreflightStaged(t.Context(), h.publishRequest(st, "large", func(ctx context.Context, w shell.Write) error { return gate.Admit(ctx, entry, w) }))
	if shell.Kind(err) != shell.BudgetExceeded || prepared.Summary.Review.Decision != shell.ReviewDecisionRequired {
		t.Fatalf("kind=%q decision=%q err=%v", shell.Kind(err), prepared.Summary.Review.Decision, err)
	}
}
