package toolhost

import (
	"errors"
	"maps"
	"time"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
// A stop that leaves the saved state unverified raises its own code, so it
// stays visible to the person.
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
	code := policycode.CommandDatabaseStopped
	switch reason {
	case shell.ReadOnly:
		data["database_readonly"] = true
	case shell.Syntax, shell.UnknownObject, shell.Unsupported:
		data["database_invalid"] = true
	case shell.UnknownName:
		data["database_unknown_name"] = true
	case shell.Uncertain:
		data["database_uncertain"] = true
		code = policycode.CommandDatabaseStateUnverified
	case shell.AlreadyPublished:
		data["database_replay"] = true
	case shell.Stale, shell.Missing:
		data["database_stale"] = true
		code = policycode.CommandDatabaseStateUnverified
	case shell.Recovery:
		data["database_recovery"] = true
		code = policycode.CommandDatabaseStateUnverified
	case shell.BudgetExceeded:
		data["database_limit"] = true
		var limit *shell.Limit
		if errors.As(err, &limit) {
			maps.Copy(data, map[string]any{"database_limit_seconds": int64(limit.Time / time.Second), "database_limit_instructions": limit.Instructions})
		}
	case shell.ReviewDenied:
		data["database_denied"] = true
	case shell.Admission:
		data["database_admission"] = true
	case shell.Execution:
		data["database_execution"] = true
	case shell.Interrupted:
		data["database_interrupted"] = true
	}
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
}

// noteLimitedFiles records the files a completed invocation left out at the
// resource limit and whether any omission came from an unscoped read.
func noteLimitedFiles(limited *workspace.StatementLimits, result shell.Result) {
	if limited != nil && result.LimitedFiles > 0 {
		limited.Add(result.LimitedFiles, result.LimitedUnscoped)
	}
}
