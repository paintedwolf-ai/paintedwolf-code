package toolhost

import (
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
func DatabaseStop(reason shell.ErrorKind, err error, result shell.Result) *toolrejection.ToolReject {
	var shapeErr *shell.UnsupportedShapeError
	if errors.As(err, &shapeErr) {
		data := map[string]any{
			"command":               "sqlite3",
			"database_shape_reason": string(shapeErr.Reason),
		}
		if shapeErr.Object != "" {
			data["database_objects"] = []string{shapeErr.Object}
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
	if len(result.Commits) > 0 {
		data["database_generation"] = result.Commits[len(result.Commits)-1].Generation
	}
	var conflictErr *shell.ConflictError
	if errors.As(err, &conflictErr) {
		data["database_conflict"] = true
		if conflictErr.Reason != "" {
			data["database_kind"] = conflictErr.Reason
		}
		if len(conflictErr.Objects) > 0 {
			data["database_objects"] = slices.Clone(conflictErr.Objects)
		}
		return &toolrejection.ToolReject{Code: "COMMAND_DATABASE_STOPPED", Data: data, NoFallback: true}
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
