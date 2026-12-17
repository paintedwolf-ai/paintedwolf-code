package toolhost

import (
	"errors"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
func DatabaseStop(reason shell.ErrorKind, err error, result shell.Result) *toolrejection.ToolReject {
	data := map[string]any{"command": "sqlite3", "database_kind": string(reason), "database_commits": int64(len(result.Commits)), "database_partial": result.Partial()}
	var statement *shell.StatementError
	if errors.As(err, &statement) && statement.Index > 0 {
		data["database_statement"] = int64(statement.Index)
	}
	if result.UnresolvedCalls > 0 {
		data["database_unresolved_calls"] = result.UnresolvedCalls
	}
	if result.LimitedFiles > 0 {
		data["database_limited_files"] = result.LimitedFiles
	}
	if result.PrefixNarrows() {
		data["database_limited_prefix"] = true
	}
	if len(result.Commits) > 0 {
		data["database_generation"] = result.Commits[len(result.Commits)-1].Generation
	}
	switch reason {
	case shell.ReadOnly:
		data["database_readonly"] = true
	case shell.Syntax, shell.UnknownObject, shell.Unsupported:
		data["database_invalid"] = true
	case shell.Uncertain:
		data["database_uncertain"] = true
	case shell.AlreadyPublished:
		data["database_replay"] = true
	case shell.Stale, shell.Missing:
		data["database_stale"] = true
	case shell.Recovery:
		data["database_recovery"] = true
	case shell.BudgetExceeded:
		data["database_limit"] = true
	case shell.ReviewDenied, shell.Admission, shell.Execution, shell.Interrupted:
		// These outcomes carry only the typed cause and operation facts.
	}
	return &toolrejection.ToolReject{Code: "COMMAND_DATABASE_STOPPED", Data: data, NoFallback: true}
}

// noteLimitedFiles adds the files a completed invocation left out at the
// resource limit to its program's count when a path prefix narrows them.
func noteLimitedFiles(limited *atomic.Int64, result shell.Result) {
	if limited != nil && result.PrefixNarrows() {
		limited.Add(result.LimitedFiles)
	}
}
