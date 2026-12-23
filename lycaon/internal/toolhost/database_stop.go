package toolhost

import (
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

// Database stop codes. A stop that leaves the saved state unverified
// (uncertain publication, a stale binding or a database that needs recovery)
// is raised separately so it stays visible to the person.
const (
	DatabaseStoppedCode         = "COMMAND_DATABASE_STOPPED"
	DatabaseStateUnverifiedCode = "COMMAND_DATABASE_STATE_UNVERIFIED"
)

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
func DatabaseStop(reason shell.ErrorKind, err error, result shell.Result) *toolrejection.ToolReject {
	var shape *shell.UnsupportedShapeError
	if errors.As(err, &shape) {
		data := map[string]any{"command": "sqlite3", "database_shape_reason": string(shape.Reason)}
		if shape.Object != "" {
			data["database_objects"] = []string{shape.Object}
		}
		return &toolrejection.ToolReject{Code: shell.CodeShapeUnsupported, Data: data, NoFallback: true}
	}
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
	var conflict *shell.ConflictError
	if errors.As(err, &conflict) {
		data["database_conflict"] = true
		if conflict.Reason != "" {
			data["database_kind"] = conflict.Reason
		}
		if len(conflict.Objects) > 0 {
			data["database_objects"] = slices.Clone(conflict.Objects)
		}
		return &toolrejection.ToolReject{Code: DatabaseStoppedCode, Data: data, NoFallback: true}
	}
	code := classifyDatabaseKind(data, reason)
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
}

// classifyDatabaseKind records the one typed cause for a stop and selects its
// code. Shell and Python stops share it so both describe a cause alike.
func classifyDatabaseKind(data map[string]any, reason shell.ErrorKind) string {
	code := DatabaseStoppedCode
	switch reason {
	case shell.ReadOnly:
		data["database_readonly"] = true
	case shell.Syntax, shell.UnknownObject, shell.Unsupported:
		data["database_invalid"] = true
	case shell.UnknownName:
		data["database_unknown_name"] = true
	case shell.Uncertain:
		data["database_uncertain"] = true
		code = DatabaseStateUnverifiedCode
	case shell.AlreadyPublished:
		data["database_replay"] = true
	case shell.Stale, shell.Missing:
		data["database_stale"] = true
		code = DatabaseStateUnverifiedCode
	case shell.Recovery:
		data["database_recovery"] = true
		code = DatabaseStateUnverifiedCode
	case shell.BudgetExceeded:
		data["database_limit"] = true
	case shell.ReviewDenied:
		data["database_denied"] = true
	case shell.Admission:
		data["database_admission"] = true
	case shell.Execution:
		data["database_execution"] = true
	case shell.Interrupted:
		data["database_interrupted"] = true
	}
	return code
}

// noteLimitedFiles records the files a completed invocation left out at the
// resource limit and whether any omission came from an unscoped read.
func noteLimitedFiles(limited *tools.DatabaseLimits, result shell.Result) {
	if limited != nil && result.LimitedFiles > 0 {
		limited.Add(result.LimitedFiles, result.LimitedUnscoped)
	}
}
