package toolhost

import (
	"errors"
	"maps"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// changeRefusals names the fact that explains each reason a change to host
// records is refused for.
var changeRefusals = map[recordrelations.WriteRefusalReason]string{
	recordrelations.ReasonWithheldKind:        "change_not_permitted",
	recordrelations.ReasonRoleDenied:          "change_not_permitted",
	recordrelations.ReasonOperationDenied:     "change_not_permitted",
	recordrelations.ReasonReadOnlyRelation:    "change_not_permitted",
	recordrelations.ReasonReadOnlyMode:        "change_in_ask_mode",
	recordrelations.ReasonContextNotAllowed:   "change_in_background",
	recordrelations.ReasonSchemaProtected:     "change_by_schema_object",
	recordrelations.ReasonConflictClause:      "change_conflict_clause",
	recordrelations.ReasonFormNotAllowed:      "change_form_refused",
	recordrelations.ReasonRowsArePermanent:    "change_form_refused",
	recordrelations.ReasonCheckImmutable:      "change_form_refused",
	recordrelations.ReasonColumnNotAllowed:    "change_value_refused",
	recordrelations.ReasonUnknownOperation:    "change_value_refused",
	recordrelations.ReasonOperationAmbiguous:  "change_value_refused",
	recordrelations.ReasonInvalidResultsAhead: "change_value_refused",
	recordrelations.ReasonNotOwnWorker:        "change_row_unknown",
	recordrelations.ReasonReferenceNotFound:   "change_row_unknown",
	recordrelations.ReasonWorkerNotFound:      "change_row_unknown",
	recordcommits.ReasonStopped:               "change_after_stop",

	recordrelations.ReasonResultUnknown:                                    "change_row_unknown",
	recordrelations.WriteRefusalReason(progress.WriteItemUnknown):          "change_row_unknown",
	recordrelations.WriteRefusalReason(progress.WriteLabelInvalid):         "change_value_refused",
	recordrelations.WriteRefusalReason(progress.WriteCheckInvalid):         "change_value_refused",
	recordrelations.WriteRefusalReason(progress.WriteStaleBasis):           "change_from_old_rows",
	recordrelations.WriteRefusalReason(progress.WriteReportTurn):           "change_on_report_turn",
	recordrelations.WriteRefusalReason(progress.WriteTooManyRows):          "change_too_many_items",
	recordrelations.WriteRefusalReason(progress.WriteNoOpenItem):           "change_without_open_item",
	recordrelations.WriteRefusalReason(progress.WritePendingAfterOptional): "change_pending_after_optional",
	recordrelations.WriteRefusalReason(progress.WriteNoWorkflow):           "change_without_workflow",
}

// changeLimits holds the numbers that the sentence of a reason names.
var changeLimits = map[recordrelations.WriteRefusalReason]map[string]any{
	recordrelations.WriteRefusalReason(progress.WriteTooManyRows):  {"max_rows": progress.MaxAuthorProgressRows},
	recordrelations.WriteRefusalReason(progress.WriteLabelInvalid): {"max_chars": progress.MaxAuthorLabelRunes},
}

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
// A stop that leaves the saved state unverified raises its own code, so it
// stays visible to the person.
func DatabaseStop(reason shell.ErrorKind, err error, result shell.Result) *toolrejection.ToolReject {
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
	case shell.RecordsCoded:
		if coded, ok := shell.RecordsCodedReject(err); ok {
			code = coded.RejectCode()
			for k, v := range coded.RejectData() {
				data[k] = v
			}
		}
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
				if rel, ok := recordrelations.Lookup(invalid.Table); ok {
					data["database_accepts"] = rel.Write.Statements()
				}
			}
			if invalid.Reason != "" {
				reason := recordrelations.WriteRefusalReason(invalid.Reason)
				if fact, ok := changeRefusals[reason]; ok {
					data[fact] = true
					maps.Copy(data, changeLimits[reason])
				} else {
					data["plan_reason"] = invalid.Reason
				}
			}
			if invalid.RowID != "" {
				data["plan_row_id"] = invalid.RowID
			}
			if invalid.Trigger != "" {
				data["database_trigger"] = invalid.Trigger
			}
		}
		code = policycode.CommandPlanInvalid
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
