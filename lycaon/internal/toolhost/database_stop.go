package toolhost

import (
	"errors"
	"slices"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
// A stop that leaves the saved state unverified raises its own code, so it
// stays visible to the person.
func DatabaseStop(reason shell.ErrorKind, err error, result shell.Result) *toolrejection.ToolReject {
	var shape *shell.UnsupportedShapeError
	if errors.As(err, &shape) {
		data := map[string]any{"command": "sqlite3"}
		noteDatabaseShape(data, shape.Reason)
		if shape.Object != "" {
			data["database_objects"] = []string{shape.Object}
		}
		return &toolrejection.ToolReject{Code: policycode.CommandDatabaseShapeUnsupported, Data: data, NoFallback: true}
	}
	data := map[string]any{"command": "sqlite3", "database_kind": string(reason), "database_commits": int64(result.Confirmed()), "database_partial": result.Partial()}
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
		return &toolrejection.ToolReject{Code: policycode.CommandDatabaseStopped, Data: data, NoFallback: true}
	}
	code := classifyDatabaseKind(data, reason, err)
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
}

// noteDatabaseShape records which kind of table change cannot be saved.
func noteDatabaseShape(data map[string]any, reason shell.UnsupportedShapeReason) {
	switch reason {
	case shell.ShapeNullableKey:
		data["database_shape_nullable_key"] = true
	case shell.ShapeWithoutRowIDSchemaChange:
		data["database_shape_without_rowid"] = true
	}
}

// classifyDatabaseKind records the one typed cause for a stop and selects its
// code. Shell and Python stops share it so both describe a cause alike.
func classifyDatabaseKind(data map[string]any, reason shell.ErrorKind, err error) policycode.Code {
	code := policycode.CommandDatabaseStopped
	switch reason {
	case shell.ReadOnly:
		data["database_readonly"] = true
	case shell.Syntax, shell.UnknownObject, shell.Unsupported:
		data["database_invalid"] = true
	case shell.UnknownName:
		code = policycode.CommandDatabaseNameUnknown
	case shell.AttachRefused:
		data["database_attach"] = true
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
		code = policycode.CommandRecordsReadOnly
	case shell.RecordsFilterRequired:
		if missing, ok := shell.RecordsFilter(err); ok {
			data["database_relation"] = string(missing.Relation)
			data["records_required"] = missing.Column
			if r, ok := recordrelations.Lookup(string(missing.Relation)); ok {
				data["records_example"] = r.Example()
			}
		}
		code = policycode.CommandRecordsFilterRequired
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
			switch denied.Reason {
			case recordrelations.ApprovalDenied:
				data["records_approval_denied"] = true
			case recordrelations.ApprovalUnanswered:
				data["records_approval_unanswered"] = true
			case recordrelations.ApprovalOtherKinds:
				data["records_approval_other_kinds"] = true
			case recordrelations.ApprovalInTransaction:
				data["records_approval_in_transaction"] = true
			case recordrelations.ApprovalRequired:
				data["records_approval_required"] = true
			}
		}
		code = policycode.CommandRecordsNotAvailable
	case shell.RecordsCopyRefused:
		if copyErr, ok := shell.RecordsCopy(err); ok {
			if len(copyErr.Relations) > 0 {
				data["records_read"] = copyErr.Relations
			}
			if copyErr.Target != "" {
				data["records_save_target"] = copyErr.Target
			}
		}
		code = policycode.CommandRecordsCopyRefused
	case shell.DatabaseHostOwned:
		if hostOwned, ok := shell.DatabaseHostOwnedRefusal(err); ok {
			data["database_relation"] = hostOwned.Table
			data["database_column"] = hostOwned.Column
		}
		code = policycode.CommandDatabaseHostOwned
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
		code = policycode.CommandPlanInvalid
	case shell.RecordsCoded:
		if coded, ok := shell.RecordsCodedReject(err); ok {
			code = coded.RejectCode()
			for k, v := range coded.RejectData() {
				data[k] = v
			}
		}
	}
	return code
}

// noteLimitedFiles records the files a completed invocation left out at the
// resource limit and whether any omission came from an unscoped read.
func noteLimitedFiles(limited *workspace.StatementLimits, result shell.Result) {
	if limited != nil && result.LimitedFiles > 0 {
		limited.Add(result.LimitedFiles, result.LimitedUnscoped)
	}
}
