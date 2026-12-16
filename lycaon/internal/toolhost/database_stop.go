package toolhost

import (
	"errors"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	case shell.RecordsReadOnly:
		target, _ := shell.RecordsWrite(err)
		data["records_write_target"] = target
		return &toolrejection.ToolReject{Code: "COMMAND_RECORDS_READ_ONLY", Data: data, NoFallback: true}
	case shell.RecordsFilterRequired:
		if missing, ok := shell.RecordsFilter(err); ok {
			data["database_relation"] = string(missing.Relation)
			data["records_required"] = missing.Column
			if r, ok := recordrelations.Lookup(string(missing.Relation)); ok {
				data["records_example"] = r.Example()
			}
		}
		return &toolrejection.ToolReject{Code: "COMMAND_RECORDS_FILTER_REQUIRED", Data: data, NoFallback: true}
	}
	return &toolrejection.ToolReject{Code: "COMMAND_DATABASE_STOPPED", Data: data, NoFallback: true}
}
