package shell

import (
	"database/sql"
	"slices"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAnnotateHostColumnsHandlesLineCommentsWithApostrophes(t *testing.T) {
	write := &recordrelations.WriteSpec{
		Columns: map[string]recordrelations.WriteColumnSpec{
			"id":    {Authority: recordrelations.ColumnAuthorityHost},
			"title": {Authority: recordrelations.ColumnAuthorityAgent},
			"state": {Authority: recordrelations.ColumnAuthorityHost},
		},
	}
	ddl := "CREATE TABLE sample (\n" +
		"  -- host's own id, shouldn't confuse quotes\n" +
		"  id TEXT,\n" +
		"  -- agent's title\n" +
		"  title TEXT,\n" +
		"  state TEXT\n" +
		")"
	got := annotateHostColumns(ddl, write)
	if strings.Count(got, "/* set by host */") != 2 {
		t.Fatalf("expected 2 host column annotations, got:\n%s", got)
	}
	if !strings.Contains(got, "id TEXT /* set by host */") || !strings.Contains(got, "state TEXT /* set by host */") {
		t.Fatalf("missing host column annotation:\n%s", got)
	}
	if strings.Contains(got, "title TEXT /* set by host */") {
		t.Fatalf("agent column was falsely annotated:\n%s", got)
	}
	db, err := sql.Open("sqlite", ":memory:")
	testutil.FailErr(t, "open sqlite", err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), got)
	testutil.FailErr(t, "execute annotated DDL", err)
}

func TestAnnotateHostColumnsOverAllRecordTables(t *testing.T) {
	for _, rel := range recordrelations.All() {
		if rel.Write == nil {
			continue
		}
		t.Run(string(rel.Name), func(t *testing.T) {
			cols := make([]string, 0, len(rel.Columns))
			for _, col := range rel.Columns {
				cols = append(cols, col+" TEXT")
			}
			rawDDL := "CREATE TABLE " + string(rel.Name) + " (" + strings.Join(cols, ", ") + ")"
			annotated := annotateHostColumns(rawDDL, rel.Write)

			for _, col := range rel.Columns {
				marked := strings.Contains(annotated, col+" TEXT /* set by host */")
				want := rel.Write.IsHostColumn(col)
				if marked != want {
					t.Errorf("%s.%s: marked=%v want=%v in %s", rel.Name, col, marked, want, annotated)
				}
			}

			// Verify both DDLs produce the exact same SQLite table columns.
			colNames := func(ddl string) []string {
				db, err := sql.Open("sqlite", ":memory:")
				testutil.FailErr(t, "open sqlite", err)
				defer func() { _ = db.Close() }()
				_, err = db.ExecContext(t.Context(), ddl)
				testutil.FailErr(t, "exec ddl", err)
				rows, err := db.QueryContext(t.Context(), "PRAGMA table_info("+string(rel.Name)+")")
				testutil.FailErr(t, "pragma table_info", err)
				defer func() { _ = rows.Close() }()
				var out []string
				for rows.Next() {
					var cid int
					var name, typ string
					var notnull, pk int
					var dflt any
					testutil.FailErr(t, "scan pragma", rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk))
					out = append(out, name)
				}
				return out
			}
			if got, want := colNames(annotated), colNames(rawDDL); !slices.Equal(got, want) {
				t.Fatalf("annotated DDL columns = %v, want %v", got, want)
			}
		})
	}
}
