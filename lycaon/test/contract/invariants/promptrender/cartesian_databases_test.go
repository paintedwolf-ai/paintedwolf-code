package promptrender

import (
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
)

func TestDatabaseCellRejectsContradictoryProjection(t *testing.T) {
	roots := databaseTopologies[3]
	valid := prompts.DatabaseClaim{Operand: roots[1].operand, Namespace: "db", Example: true}
	for _, fault := range []string{"", "stale-write", "hidden", "omitted", "retargeted"} {
		rows := []map[string]any{{}, {"database": valid}, {"database": prompts.DatabaseClaim{Operand: roots[2].operand}}}
		switch fault {
		case "stale-write":
			bad := valid
			bad.Writable = true
			rows[1]["database"] = bad
		case "hidden":
			rows[0]["database"] = valid
		case "omitted":
			delete(rows[1], "database")
		case "retargeted":
			rows[1]["database"] = prompts.DatabaseClaim{Operand: roots[1].operand}
			rows[2]["database"] = prompts.DatabaseClaim{Operand: roots[2].operand, Namespace: "db", Example: true}
		}
		if err := databaseCellError(rows, roots, true, false, prompts.DatabaseWorked); (fault == "") != (err == nil) {
			t.Fatalf("fault %q returned %v", fault, err)
		}
	}
}

func TestDatabaseProgramsResolveOnlyAdmittedOperands(t *testing.T) {
	roots := []databaseAxis{{namespace: "db", basename: "hidden.db", hidden: true}, {namespace: "db_2", basename: "a b.db"}, {namespace: "db_2", basename: "other.db"}}
	for _, tc := range []struct {
		list, query string
		ok          bool
	}{
		{`ls "${db_2}"/*.db`, `sqlite3 "${db_2}/a b.db" "SELECT 1"`, true},
		{`ls "$db_2/*.db"`, `sqlite3 "$db_2/a b.db" "SELECT 1"`, false},
		{`ls "$db_2"/*`, `sqlite3 "$db_2/a b.db" "SELECT 1"`, false},
		{`ls "$db"/*.db`, `sqlite3 "$db_2/a b.db" "SELECT 1"`, false},
		{`ls "$db_2"/*.db`, `sqlite3 "$db_2/other.db" "SELECT 1"`, false},
		{`ls "$db_2"/*.db`, `sqlite3 "$db/hidden.db" "SELECT 1"`, false},
	} {
		rendered := "`" + tc.list + "`\n`" + tc.query + "`"
		if _, err := checkDatabasePrograms(rendered, roots, true, true, true, false, false); (err == nil) != tc.ok {
			t.Errorf("operand check %s: %v", rendered, err)
		}
		if _, err := checkDatabasePrograms(rendered, roots, true, false, true, false, false); err == nil {
			t.Fatal("listing accepted without authority")
		}
	}
}
