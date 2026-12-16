package commandmode

import (
	"github.com/lycaon/lycaon/internal/commandprogram"
)

// SelectDatabaseMode applies only after managed operand resolution. A
// read-only command surface can only select query, including deferred stdin.
func SelectDatabaseMode(bound commandprogram.BoundArgv, readOnly bool) (string, bool) {
	if bound.Command != "sqlite3" || len(bound.Operands()) == 0 {
		return "", false
	}
	if _, ok := bound.Last("-readonly"); ok || readOnly {
		return "query", true
	}
	return "session", true
}
