package db

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/db/migrations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReviewAssignmentMigrationPreservesBaseline(t *testing.T) {
	original, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.1", "store.db"))
	testutil.FailErr(t, "read released corpus", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released corpus", os.WriteFile(path, original, 0600))
	source, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released source", err)
	defer source.Close()
	baseline, err := inspectSchema(t.Context(), source)
	testutil.FailErr(t, "read released baseline", err)
	step := migrations.SourceNamespace()
	if want := releasedBaseline(t, 1); baseline != want {
		t.Fatalf("released baseline is %+v; released %+v", baseline, want)
	}
	tx, err := source.BeginTx(t.Context(), nil)
	testutil.FailErr(t, "begin migration", err)
	testutil.FailErr(t, "apply migration", step.Apply(t.Context(), tx))
	testutil.FailErr(t, "validate migration", step.Validate(t.Context(), tx))
	shape, err := ShapeDigest(t.Context(), tx)
	testutil.FailErr(t, "read migrated shape", err)
	if want := releasedBaseline(t, 2).Shape; shape != want {
		t.Fatalf("migration shape %s, want %s", shape, want)
	}
	testutil.FailErr(t, "rollback migration", tx.Rollback())
	restored, err := inspectSchema(t.Context(), source)
	testutil.FailErr(t, "inspect rollback", err)
	if restored != baseline {
		t.Fatal("rollback changed baseline")
	}
}

func TestReleasedCorpusUpgradesWithoutChangingRetainedRows(t *testing.T) {
	original, err := os.ReadFile(filepath.Join("..", "..", "testdata", "upgrade-corpus", "1.0.1", "store.db"))
	testutil.FailErr(t, "read released corpus", err)
	path := filepath.Join(t.TempDir(), "store.db")
	testutil.FailErr(t, "copy released corpus", os.WriteFile(path, original, 0600))
	reader, err := OpenReadOnly(t.Context(), path)
	testutil.FailErr(t, "inspect copied corpus", err)
	tables := []string{"sessions", "messages", "worker_jobs", "worker_results", "workflow_runs"}
	before := map[string][]string{}
	columns := map[string]string{}
	for _, table := range tables {
		rows, err := reader.QueryContext(t.Context(), "SELECT * FROM "+table)
		testutil.FailErr(t, "read retained rows", err)
		names, err := rows.Columns()
		testutil.FailErr(t, "read retained columns", err)
		testutil.FailErr(t, "close column inspection", rows.Close())
		quoted := make([]string, len(names))
		beforeExprs := make([]string, len(names))
		for i, name := range names {
			quoted[i] = `"` + name + `"`
			beforeExprs[i] = `"` + name + `"`
			if table == "messages" && name == "draft_status" {
				// Revision 5 DeclaredVocabularyLists rewrites committed assistant tool drafts to step.
				beforeExprs[i] = `CASE WHEN "role" = 'assistant' AND "draft_status" = 'committed' AND "tool_calls" IS NOT NULL AND "tool_calls" != '' AND "tool_calls" != '[]' THEN 'step' ELSE "draft_status" END AS "draft_status"`
			}
		}
		columns[table] = strings.Join(quoted, ",")
		beforeRows, err := reader.QueryContext(t.Context(), "SELECT "+strings.Join(beforeExprs, ",")+" FROM "+table)
		testutil.FailErr(t, "read retained rows", err)
		before[table] = retainedRows(t, beforeRows)
	}
	released, err := inspectSchema(t.Context(), reader)
	testutil.FailErr(t, "inspect released baseline", err)
	testutil.FailErr(t, "close inspection", reader.Close())
	testutil.FailErr(t, "upgrade copied corpus", UpgradeStaged(t.Context(), path))
	testutil.FailErr(t, "reopen already upgraded corpus", UpgradeStaged(t.Context(), path))
	reader, err = OpenReadOnly(t.Context(), path)
	testutil.FailErr(t, "inspect upgraded corpus", err)
	defer reader.Close()
	for _, table := range tables {
		rows, err := reader.QueryContext(t.Context(), "SELECT "+columns[table]+" FROM "+table)
		testutil.FailErr(t, "read upgraded rows", err)
		if !reflect.DeepEqual(before[table], retainedRows(t, rows)) {
			t.Errorf("migration changed retained %s rows", table)
		}
	}
	baseline, err := inspectSchema(t.Context(), reader)
	testutil.FailErr(t, "inspect migrated baseline", err)
	target, err := CurrentBaseline(t.Context())
	testutil.FailErr(t, "load target baseline", err)
	if baseline != target {
		t.Fatalf("upgraded baseline=%+v, want %+v", baseline, target)
	}
	ledger, err := reader.QueryContext(t.Context(), "SELECT from_revision, to_revision FROM schema_migrations ORDER BY to_revision")
	testutil.FailErr(t, "read migration ledger", err)
	defer ledger.Close()
	next := -1
	stepsFromRelease := 0
	for ledger.Next() {
		var from, to int
		testutil.FailErr(t, "scan migration ledger", ledger.Scan(&from, &to))
		if next >= 0 && from != next {
			t.Fatalf("migration ledger skips from revision %d to %d", next, from)
		}
		if from == released.Revision {
			stepsFromRelease++
		}
		next = to
	}
	testutil.FailErr(t, "iterate migration ledger", ledger.Err())
	if stepsFromRelease != 1 {
		t.Fatalf("migration ledger has %d steps from released revision %d, want 1", stepsFromRelease, released.Revision)
	}
	if next != target.Revision {
		t.Fatalf("migration ledger ends at revision %d, want %d", next, target.Revision)
	}
}

func retainedRows(t *testing.T, rows *sql.Rows) []string {
	t.Helper()
	defer rows.Close()
	columns, err := rows.Columns()
	testutil.FailErr(t, "read row columns", err)
	var out []string
	for rows.Next() {
		values := make([]any, len(columns))
		refs := make([]any, len(columns))
		for i := range refs {
			refs[i] = &values[i]
		}
		testutil.FailErr(t, "read retained row", rows.Scan(refs...))
		raw, err := json.Marshal(values)
		testutil.FailErr(t, "encode retained row", err)
		out = append(out, string(raw))
	}
	testutil.FailErr(t, "finish retained rows", rows.Err())
	slices.Sort(out)
	return out
}
