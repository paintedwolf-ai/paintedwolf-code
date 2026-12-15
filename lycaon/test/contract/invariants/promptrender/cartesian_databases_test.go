package promptrender

import (
	"testing"

	"github.com/lycaon/lycaon/internal/prompts"
)

func TestDatabaseCellRejectsContradictoryProjection(t *testing.T) {
	roots := databaseTopologies[3]
	valid := prompts.DatabaseClaim{Operand: roots[1].operand}
	example := "sqlite3 " + valid.Operand + " '" + prompts.DatabaseRankingSQL + "'"
	for _, fault := range []string{"", "stale-write", "hidden", "omitted", "retargeted"} {
		rows := []map[string]any{{}, {"database": valid, "database_example": example}, {"database": prompts.DatabaseClaim{Operand: roots[2].operand}}}
		switch fault {
		case "stale-write":
			rows[1]["database"] = prompts.DatabaseClaim{Operand: valid.Operand, Writable: true}
		case "hidden":
			rows[0]["database"] = valid
		case "omitted":
			delete(rows[1], "database")
		case "retargeted":
			rows[1]["database_example"] = "sqlite3 " + roots[2].operand + " '" + prompts.DatabaseRankingSQL + "'"
		}
		if err := databaseCellError(rows, roots, true, false, true); (fault == "") != (err == nil) {
			t.Fatalf("fault %q returned %v", fault, err)
		}
	}
}
