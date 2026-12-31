package sqlshape

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	_ "modernc.org/sqlite"
)

// Leaving branches out gives what SQLite returns when these branches have no rows.
func TestACompoundWithoutSomeBranchesReturnsTheRowsOfTheOthers(t *testing.T) {
	database, err := sql.Open("sqlite", ":memory:")
	testutil.FailErr(t, "open database", err)
	t.Cleanup(func() { _ = database.Close() })
	database.SetMaxOpenConns(1)
	_, err = database.ExecContext(t.Context(), `CREATE TABLE a(n INTEGER); CREATE TABLE b(n INTEGER); CREATE TABLE c(n INTEGER);
		INSERT INTO a VALUES (1),(1),(5); INSERT INTO b VALUES (1),(2),(9); INSERT INTO c VALUES (2),(2),(7)`)
	testutil.FailErr(t, "fill database", err)
	rows := func(tx *sql.Tx, statement string, params []ParamValue) []int64 {
		t.Helper()
		args := make([]any, len(params))
		for i, param := range params {
			args[i] = param.Any()
		}
		result, err := tx.QueryContext(t.Context(), statement, args...)
		testutil.FailErr(t, statement, err)
		defer func() { _ = result.Close() }()
		var out []int64
		for result.Next() {
			var n int64
			testutil.FailErr(t, "scan", result.Scan(&n))
			out = append(out, n)
		}
		testutil.FailErr(t, "rows", result.Err())
		return out
	}
	params := []ParamValue{IntParam(8), IntParam(6), IntParam(0)}
	for _, statement := range []string{
		"SELECT n FROM a WHERE n < ? UNION ALL SELECT n FROM b WHERE n < ? UNION ALL SELECT n FROM c WHERE n > ? ORDER BY n DESC",
		"SELECT n FROM a WHERE n < ? UNION SELECT n FROM b WHERE n < ? UNION ALL SELECT n FROM c WHERE n > ? ORDER BY n",
		"SELECT n FROM a WHERE n < ? UNION ALL SELECT n FROM b WHERE n < ? UNION SELECT n FROM c WHERE n > ? ORDER BY n;",
		"WITH small(n) AS (SELECT n FROM a WHERE n < ?) SELECT n FROM small UNION ALL SELECT n FROM (SELECT n FROM b UNION SELECT n FROM b) WHERE n < ? UNION ALL SELECT n FROM c WHERE n > ? LIMIT 3",
		"SELECT n FROM a WHERE n < ?1 UNION ALL SELECT n FROM b WHERE n > ?3 UNION ALL SELECT n FROM c WHERE n < ?2 AND n < ?1 ORDER BY n",
		"SELECT n FROM a WHERE n < ?2 UNION ALL SELECT n FROM b WHERE n > ? UNION ALL SELECT n FROM c WHERE n < ?1 ORDER BY n",
	} {
		compound, ok := SplitCompound(statement)
		if !ok || compound.Branches() != 3 {
			t.Fatalf("%s has %d branches", statement, compound.Branches())
		}
		for kept := range 8 {
			tx, err := database.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin", err)
			var keep []int
			for i := range 3 {
				if kept&(1<<i) != 0 {
					keep = append(keep, i)
				}
			}
			only, values := compound.Only([]string{"n"}, params, keep...)
			got := rows(tx, only, values)
			for i, table := range []string{"a", "b", "c"} {
				if !slices.Contains(keep, i) {
					_, err := tx.ExecContext(t.Context(), "DELETE FROM "+table)
					testutil.FailErr(t, "empty "+table, err)
				}
			}
			if want := rows(tx, statement, params); !slices.Equal(got, want) {
				t.Errorf("%s\nbranches %v give %v, want %v", statement, keep, got, want)
			}
			testutil.FailErr(t, "roll back", tx.Rollback())
		}
	}
	for _, statement := range []string{
		"SELECT 1", "SELECT 1 INTERSECT SELECT 2", "SELECT * FROM (SELECT 1 UNION SELECT 2)",
		// The other branches can take these rows out of the answer.
		"SELECT n FROM a UNION SELECT n FROM b ORDER BY n LIMIT 1", "SELECT n FROM a UNION ALL SELECT n FROM b LIMIT 1 OFFSET 1", "SELECT n FROM a UNION ALL SELECT n FROM b LIMIT 1, 1",
		"SELECT n FROM a UNION ALL SELECT n FROM b LIMIT (SELECT count(*) = 0 FROM c)", "SELECT n FROM a UNION ALL SELECT n FROM b LIMIT NOT EXISTS (SELECT 1 FROM c)",
	} {
		if _, ok := SplitCompound(statement); ok {
			t.Errorf("%s was split", statement)
		}
	}
}
