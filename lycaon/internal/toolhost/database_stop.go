package toolhost

import (
	"errors"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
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
	data := map[string]any{"command": "sqlite3", "database_kind": string(reason), "database_commits": int64(result.Confirmed()), "database_partial": result.Partial()}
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
	code := DatabaseStoppedCode
	switch reason {
	case shell.ReadOnly:
		data["database_readonly"] = true
	case shell.Syntax, shell.UnknownObject, shell.Unsupported:
		data["database_invalid"] = true
	case shell.UnknownName:
		code = projectpaths.DatabaseNameUnknownCode
	case shell.AttachRefused:
		data["database_attach"] = true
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
	case shell.RecordsHeld:
		data["database_held"] = true
	case shell.Interrupted:
		data["database_interrupted"] = true
	case shell.RecordsReadOnly:
		target, _ := shell.RecordsWrite(err)
		data["records_write_target"] = target
		code = "COMMAND_RECORDS_READ_ONLY"
	case shell.RecordsFilterRequired:
		if missing, ok := shell.RecordsFilter(err); ok {
			data["database_relation"] = string(missing.Relation)
			data["records_required"] = missing.Column
			if r, ok := recordrelations.Lookup(string(missing.Relation)); ok {
				data["records_example"] = r.Example()
			}
		}
		code = "COMMAND_RECORDS_FILTER_REQUIRED"
	case shell.RecordsNotAvailable:
		if denied, ok := shell.RecordsDenied(err); ok {
			if denied.Relation != "" {
				data["database_relation"] = string(denied.Relation)
			}
			if denied.Kind != "" {
				data["records_kind"] = string(denied.Kind)
			}
			if denied.Reader != "" {
				data["records_reader"] = denied.Reader
			}
			if denied.Scope != "" {
				data["records_scope"] = denied.Scope
			}
		}
		code = "COMMAND_RECORDS_NOT_AVAILABLE"
	case shell.RecordsCopyRefused:
		if copyErr, ok := shell.RecordsCopy(err); ok {
			if len(copyErr.Relations) > 0 {
				data["records_read"] = copyErr.Relations
			}
			if copyErr.Target != "" {
				data["records_save_target"] = copyErr.Target
			}
		}
		code = "COMMAND_RECORDS_COPY_REFUSED"
	case shell.DatabaseHostOwned:
		if hostOwned, ok := shell.DatabaseHostOwnedRefusal(err); ok {
			data["database_relation"] = hostOwned.Table
			data["database_column"] = hostOwned.Column
		}
		code = "COMMAND_DATABASE_HOST_OWNED"
	case shell.PlanInvalid:
		if invalid, ok := shell.PlanInvalidRefusal(err); ok {
			if invalid.Table != "" {
				data["database_relation"] = invalid.Table
			}
			if invalid.Reason != "" {
				data["plan_reason"] = invalid.Reason
			}
			if invalid.RowID != "" {
				data["plan_row_id"] = invalid.RowID
			}
			if invalid.Trigger != "" {
				data["database_trigger"] = invalid.Trigger
			}
		}
		code = "COMMAND_PLAN_INVALID"
	}
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
}
