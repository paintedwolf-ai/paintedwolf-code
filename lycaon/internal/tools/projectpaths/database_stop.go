package projectpaths

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/howl/hardening"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// changeRefusals names the fact that explains each reason a change to host
// records is refused for.
var changeRefusals = map[recordrelations.WriteRefusalReason]string{
	recordrelations.ReasonWriteKindWithheld:   "change_not_permitted",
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
	recordrelations.ReasonResultUnknown:       "change_row_unknown",
	recordcommits.ReasonStopped:               "change_after_stop",

	recordrelations.WriteRefusalReason(progress.WriteTooManyRows):          "change_too_many_items",
	recordrelations.WriteRefusalReason(progress.WriteNoOpenItem):           "change_without_open_item",
	recordrelations.WriteRefusalReason(progress.WritePendingAfterOptional): "change_pending_after_optional",
	recordrelations.WriteRefusalReason(progress.WriteLabelInvalid):         "change_value_refused",
	recordrelations.WriteRefusalReason(progress.WriteCheckInvalid):         "change_value_refused",
	recordrelations.WriteRefusalReason(progress.WriteItemUnknown):          "change_row_unknown",
	recordrelations.WriteRefusalReason(progress.WriteStaleBasis):           "change_from_old_rows",
	recordrelations.WriteRefusalReason(progress.WriteNoWorkflow):           "change_without_workflow",
	recordrelations.WriteRefusalReason(progress.WriteReportTurn):           "change_on_report_turn",
}

// ChangeRefusals lists the reasons with an explanation of their own.
func ChangeRefusals() []recordrelations.WriteRefusalReason {
	return slices.Sorted(maps.Keys(changeRefusals))
}

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
// A stop that leaves the saved state unverified raises its own code, so it
// stays visible to the person. The code's policy explains the reason.
func DatabaseStop(reason shell.ErrorKind, err error, result shell.Result) *toolrejection.ToolReject {
	data := map[string]any{"command": "sqlite3", "database_commits": int64(result.Confirmed()), "database_partial": result.Partial()}
	var statement *shell.StatementError
	if errors.As(err, &statement) {
		stoppedAt(data, statement, reason)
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
	if reason.IsStopped() || reason.IsStateUnverified() {
		data["database_reason"] = string(reason)
	}
	if reason == shell.BudgetExceeded {
		var limit *hardening.Limit
		if errors.As(err, &limit) {
			limitFacts(data, limit)
		}
		var memory *toolcontract.ProgramMemoryLimitError
		if errors.As(err, &memory) {
			data["database_limit_memory_mib"] = memory.Maximum >> 20
		}
		if errors.Is(err, graph.ErrLimit) {
			data["database_limit_analysis"] = true
		}
		var large *relation.TooLarge
		if errors.As(err, &large) {
			data["database_calls_needed"] = large.Calls
			data["database_calls_limit"] = large.Limit
			if large.Within != "" {
				data["database_narrower_path"] = large.Within
			}
		}
	}
	if reason == shell.Filling {
		var filling *relation.Filling
		if errors.As(err, &filling) {
			data["database_files_read"] = filling.Read
			data["database_files_total"] = filling.Total
		}
	}
	code := policycode.CommandDatabaseStateUnverified
	if reason.IsStopped() {
		code = policycode.CommandDatabaseStopped
	}
	switch reason {
	case shell.UnknownName:
		code = policycode.CommandDatabaseNameUnknown
	case shell.RecordsReadOnly:
		target, _ := shell.RecordsWrite(err)
		data["records_write_target"] = target
		code = policycode.CommandRecordsReadOnly
	case shell.RecordsFilterRequired:
		if missing, ok := shell.RecordsFilter(err); ok {
			data["database_relation"] = string(missing.Relation)
			data["records_required"] = missing.Column
			if missing.WrongType {
				data["records_wrong_type"] = true
			}
			if r, ok := recordrelations.Lookup(string(missing.Relation)); ok {
				if !missing.WrongType || r.RequiresColumn(missing.Column) {
					data["records_example"] = r.Example()
				}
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
			case recordrelations.OnlyCoordinatorRows:
				data["records_only_coordinator"] = true
			case recordrelations.OnlyReviewerRows:
				data["records_only_reviewer"] = true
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
			if len(invalid.Accepts) > 0 {
				data["database_accepts"] = invalid.Accepts
			}
			if invalid.Reason != "" {
				if fact, ok := changeRefusals[recordrelations.WriteRefusalReason(invalid.Reason)]; ok {
					data[fact] = true
				} else {
					data["plan_reason"] = invalid.Reason
				}
				switch progress.WriteRefusalReason(invalid.Reason) {
				case progress.WriteLabelInvalid:
					data["max_chars"] = progress.MaxAuthorLabelRunes
				case progress.WriteTooManyRows:
					data["max_rows"] = progress.MaxAuthorProgressRows
				default:
					// The other reasons state no bound.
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
	case shell.RecordsCoded:
		if coded, ok := shell.RecordsCodedReject(err); ok {
			code = coded.RejectCode()
			for k, v := range coded.RejectData() {
				data[k] = v
			}
			// Other tools raise the same codes, so the text asks who did.
			data["database_query"] = true
		}
	case shell.BudgetExceeded:
		if limit, ok := errors.AsType[*recordrelations.WorkLimitError](err); ok && len(limit.NarrowBy) > 0 {
			data["database_limit_relation"] = string(limit.Relation)
			data["database_limit_filters"] = limit.NarrowBy
		}
	case shell.ReadOnly, shell.Unsupported, shell.Syntax, shell.UnknownObject,
		shell.AttachRefused, shell.Recovery, shell.Stale, shell.Admission,
		shell.Execution, shell.UncommittedTransaction, shell.Uncertain, shell.Unreadable,
		shell.RecordsHeld, shell.Busy, shell.SourceChanged, shell.Interrupted,
		shell.Filling, shell.AlreadyPublished:
		// Handled by CommandDatabaseStopped or CommandDatabaseStateUnverified above.
	}
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
}

// limitFacts states a bound of the host in the unit its policy text uses.
func limitFacts(data map[string]any, limit *hardening.Limit) {
	switch limit.Bound {
	case hardening.BoundStatement:
		data["database_limit_statement_kib"] = limit.Max >> 10
	case hardening.BoundScript:
		data["database_limit_script_kib"] = limit.Max >> 10
	case hardening.BoundStatements:
		data["database_limit_statements"] = limit.Max
	case hardening.BoundRows:
		data["database_limit_rows"] = limit.Max
	case hardening.BoundOutput:
		data["database_limit_output_kib"] = limit.Max >> 10
	case hardening.BoundValue:
		data["database_limit_value_kib"] = limit.Max >> 10
	case hardening.BoundObjects:
		data["database_limit_objects"] = limit.Max
	case hardening.BoundName:
		data["database_limit_name_bytes"] = limit.Max
	case hardening.BoundDatabase:
		data["database_limit_database_mib"] = limit.Max >> 20
	case hardening.BoundSession:
		data["database_limit_session_mib"] = limit.Max >> 20
	case hardening.BoundDatabases:
		data["database_limit_databases"] = limit.Max
	case hardening.BoundLinks:
		data["database_limit_links"] = limit.Max
	default:
		data["database_limit_seconds"] = int64(limit.Time / time.Second)
		data["database_limit_instructions"] = limit.Instructions
	}
}

// stoppedAt quotes the script back to its author. A place to continue from is
// exact, so an uncertain commit has none, and damaged data cannot be continued.
func stoppedAt(data map[string]any, statement *shell.StatementError, reason shell.ErrorKind) {
	if at := statement.At; at.Line > 0 {
		data["database_line"], data["database_text"] = int64(at.Line), codeSpan(at.Text)
	}
	resume := statement.Resume
	if resume == nil || reason == shell.Uncertain || reason == shell.Recovery {
		return
	}
	data["database_resume_line"], data["database_resume_text"] = int64(resume.Line), codeSpan(resume.Text)
	if resume.Repeat > 0 {
		data["database_resume_repeat"] = int64(resume.Repeat)
	}
	for fact, set := range map[string]bool{
		"database_resume_saved":     resume.Saved,
		"database_lost_attachments": resume.Lost.Attachments,
		"database_lost_temporary":   resume.Lost.TempTables,
		"database_lost_parameters":  resume.Lost.Parameters,
		"database_lost_rows":        resume.Lost.TempRows,
	} {
		if set {
			data[fact] = true
		}
	}
	var lost []string
	for _, f := range resume.Lost.Functions {
		lost = append(lost, fmt.Sprintf("%s() = %d", f.Name, f.Value))
	}
	if len(lost) > 0 {
		data["database_lost_functions"] = lost
	}
}

// codeSpan quotes text exactly, with a fence longer than any it contains.
func codeSpan(text string) string {
	longest, run := 0, 0
	for _, r := range text {
		if r != '`' {
			run = 0
			continue
		}
		run++
		longest = max(longest, run)
	}
	fence := strings.Repeat("`", longest+1)
	if longest > 0 {
		return fence + " " + text + " " + fence
	}
	return fence + text + fence
}
