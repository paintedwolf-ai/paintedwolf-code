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
