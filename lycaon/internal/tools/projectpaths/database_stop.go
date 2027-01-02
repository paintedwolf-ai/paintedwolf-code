package projectpaths

import (
	"errors"
	"fmt"
	"log/slog"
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
	"github.com/lycaon/lycaon/internal/workflow/review/reviewdetails"
)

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
		budgetFacts(data, err)
	}
	rowCountFacts(data, err)
	sqlFaultFacts(data, err)
	if reason == shell.Filling {
		var filling *relation.Filling
		if errors.As(err, &filling) {
			data["database_files_read"] = filling.Read
			data["database_files_total"] = filling.Total
		}
	}
	logRecordStop(reason, err)
	code := policycode.CommandDatabaseStateUnverified
	if reason.IsStopped() {
		code = policycode.CommandDatabaseStopped
	}
	var review *reviewdetails.Details
	switch reason {
	case shell.UnknownName:
		code = policycode.CommandDatabaseNameUnknown
	case shell.RecordsReadOnly:
		target, onlyCoordinator := shell.RecordsWrite(err)
		data["records_write_target"] = target
		if onlyCoordinator {
			data["records_coordinator_writes"] = true
			data["records_directs_workers"] = recordrelations.Name(target).DirectsWorkers()
		}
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
			case recordrelations.WithoutReader:
				data["records_without_reader"] = true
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
			if copyErr.Unseen {
				data["records_values_unseen"] = true
			}
		}
		code = policycode.CommandRecordsCopyRefused
	case shell.DatabaseHostOwned:
		if hostOwned, ok := shell.DatabaseHostOwnedRefusal(err); ok {
			data["database_relation"] = hostOwned.Table
			if len(hostOwned.Columns) > 0 {
				data["database_column"] = strings.Join(hostOwned.Columns, ", ")
			} else {
				data["database_column"] = hostOwned.Column
			}
			if len(hostOwned.Allowed) > 0 {
				allowed := make([]string, len(hostOwned.Allowed))
				for i, c := range hostOwned.Allowed {
					allowed[i] = codeSpan(c)
				}
				data["database_columns"] = allowed
			}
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
			explainChange(data, recordrelations.WriteRefusalReason(invalid.Reason))
			switch progress.WriteRefusalReason(invalid.Reason) {
			case progress.WriteLabelInvalid:
				data["max_chars"] = progress.MaxAuthorLabelRunes
			case progress.WriteTooManyRows:
				data["max_rows"] = progress.MaxAuthorProgressRows
			default:
				// The other reasons state no bound.
			}
			if invalid.RowID != "" {
				data["plan_row_id"] = invalid.RowID
			}
			if invalid.Trigger != "" {
				data["database_trigger"] = invalid.Trigger
			}
		}
		code = policycode.CommandPlanInvalid
		if data["change_in_ask_mode"] == true {
			code = policycode.SessionAskModeActive
		}
	case shell.RecordsCoded:
		if coded, ok := shell.RecordsCodedReject(err); ok {
			code = coded.RejectCode()
			for k, v := range coded.RejectData() {
				data[k] = v
			}
			if refused, ok := errors.AsType[*recordrelations.RequestRefusedError](err); ok {
				review = refused.Review
			}
			// Other tools raise the same codes, so the text asks who did.
			data["database_query"] = true
		}
	case shell.Admission:
		if fn, ok := shell.FunctionRefused(err); ok {
			data["database_refused_function"] = codeSpan(fn)
		}
	case shell.BudgetExceeded:
		if limit, ok := errors.AsType[*recordrelations.WorkLimitError](err); ok && len(limit.NarrowBy) > 0 {
			data["database_limit_relation"] = string(limit.Relation)
			data["database_limit_filters"] = limit.NarrowBy
		}
	case shell.ReadOnly, shell.Unsupported, shell.Syntax, shell.UnknownObject, shell.ValueCount,
		shell.AttachRefused, shell.Recovery, shell.Stale,
		shell.Execution, shell.UncommittedTransaction, shell.Uncertain, shell.Unreadable,
		shell.RecordsHeld, shell.Busy, shell.SourceChanged, shell.Interrupted,
		shell.Filling, shell.AlreadyPublished, shell.RecordsFailed:
		// Handled by CommandDatabaseStopped or CommandDatabaseStateUnverified above.
	}
	return &toolrejection.ToolReject{Code: code, Data: data, ReviewDetails: review, NoFallback: true}
}

func logRecordStop(reason shell.ErrorKind, err error) {
	if reason == shell.RecordsFailed {
		slog.Error("record change failed", "error", causes(err))
	} else if reason == shell.Execution {
		if _, ok := shell.RecoveryDatabase(err); ok {
			slog.Error("record read failed", "error", causes(err))
		}
	}
}

// sqlFaultFacts states where SQL does not compile, and why, in the author's own
// words.
func sqlFaultFacts(data map[string]any, err error) {
	if wrong, ok := shell.StatementParameters(err); ok {
		data["database_parameters_differ"] = true
		data["database_parameters"], data["database_parameter_values"] = int64(wrong.Parameters), int64(wrong.Values)
		if wrong.Missing != "" {
			data["database_parameter_missing"] = codeSpan(wrong.Missing)
		}
		if wrong.Unsupported {
			data["database_parameter_unsupported"] = true
		}
		if wrong.OtherForm {
			data["database_parameter_other_form"] = true
		}
	}
	fault, ok := shell.SQLFault(err)
	if !ok {
		return
	}
	if fault.At.Line > 0 {
		data["database_fault_line"], data["database_fault_column"] = int64(fault.At.Line), int64(fault.At.Column)
	}
	for fact, text := range map[string]string{
		"database_fault_text": fault.Text, "database_fault_before": fault.Before,
		"database_missing_table": fault.Table, "database_missing_column": fault.Column,
	} {
		if text != "" {
			data[fact] = codeSpan(text)
		}
	}
	if len(fault.Columns) > 0 {
		columns := make([]string, len(fault.Columns))
		for i, column := range fault.Columns {
			columns[i] = codeSpan(column)
		}
		data["database_columns"] = columns
		if fault.ColumnsMore > 0 {
			data["database_columns_more"] = int64(fault.ColumnsMore)
		}
	}
	switch fault.HeldBy {
	case recordrelations.RootDatabase:
		data["database_table_in_folder"] = true
	case recordrelations.RecordsDatabase:
		data["database_table_in_records"] = true
	}
	if fault.Bracket != nil {
		data["database_bracket_line"], data["database_bracket_column"] = int64(fault.Bracket.Line), int64(fault.Bracket.Column)
	}
	switch fault.Kind {
	case shell.SQLEnded:
		data["database_fault_ended"] = true
	case shell.SQLQuoteOpen:
		data["database_fault_quote"] = true
	case shell.SQLNameUnresolved:
		if fault.At.Line > 0 {
			data["database_fault_name"] = true
		}
	case shell.SQLFunctionRefused:
		if fault.At.Line > 0 {
			data["database_fault_function"] = true
		}
	case shell.SQLUnexpected, shell.SQLPartRefused, shell.SQLTableMissing, shell.SQLColumnMissing:
		// The place, or the missing name, says all.
	}
}

// causes is the innermost text of every branch of err. The outer errors of a
// database stop say only its kind.
func causes(err error) string {
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		var texts []string
		for _, branch := range e.Unwrap() {
			texts = append(texts, causes(branch))
		}
		return strings.Join(texts, "; ")
	case interface{ Unwrap() error }:
		if inner := e.Unwrap(); inner != nil {
			return causes(inner)
		}
	}
	return err.Error()
}

// explainChange states the fact that explains why a change to host records was
// refused.
func explainChange(data map[string]any, reason recordrelations.WriteRefusalReason) {
	switch reason {
	case recordrelations.ReasonWriteKindWithheld,
		recordrelations.ReasonOperationDenied,
		recordrelations.ReasonReadOnlyRelation:
		data["change_not_permitted"] = true
	case recordrelations.ReasonReadOnlyMode:
		data["change_in_ask_mode"] = true
	case recordrelations.ReasonContextNotAllowed:
		data["change_in_background"] = true
	case recordrelations.ReasonSchemaProtected:
		data["change_by_schema_object"] = true
	case recordrelations.ReasonConflictClause:
		data["change_conflict_clause"] = true
	case recordrelations.ReasonFormNotAllowed,
		recordrelations.ReasonRowsArePermanent,
		recordrelations.ReasonCheckImmutable:
		data["change_form_refused"] = true
	case recordrelations.ReasonColumnNotAllowed,
		recordrelations.ReasonUnknownOperation,
		recordrelations.ReasonOperationAmbiguous,
		recordrelations.ReasonInvalidResultsAhead,
		recordrelations.WriteRefusalReason(progress.WriteLabelInvalid),
		recordrelations.WriteRefusalReason(progress.WriteCheckInvalid):
		data["change_value_refused"] = true
	case recordrelations.ReasonNotOwnWorker,
		recordrelations.ReasonReferenceNotFound,
		recordrelations.ReasonWorkerNotFound,
		recordrelations.ReasonResultUnknown,
		recordrelations.WriteRefusalReason(progress.WriteItemUnknown):
		data["change_row_unknown"] = true
	case recordrelations.ReasonPathOutsideFolders:
		data["change_path_outside"] = true
	case recordcommits.ReasonStopped:
		data["change_after_stop"] = true
	case recordrelations.WriteRefusalReason(progress.WriteTooManyRows):
		data["change_too_many_items"] = true
	case recordrelations.WriteRefusalReason(progress.WriteNoOpenItem):
		data["change_without_open_item"] = true
	case recordrelations.WriteRefusalReason(progress.WritePendingAfterOptional):
		data["change_pending_after_optional"] = true
	case recordrelations.WriteRefusalReason(progress.WriteStaleBasis):
		data["change_from_old_rows"] = true
	case recordrelations.WriteRefusalReason(progress.WriteNoWorkflow):
		data["change_without_workflow"] = true
	case recordrelations.WriteRefusalReason(progress.WriteReportTurn):
		data["change_on_report_turn"] = true
	default:
		// A reason without a fact of its own is explained by the policy's general text.
	}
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

func budgetFacts(data map[string]any, err error) {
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

func rowCountFacts(data map[string]any, err error) {
	count, ok := shell.RowCounts(err)
	if !ok {
		return
	}
	data["database_columns_named"] = count.Columns
	data["database_values_given"] = count.Values
	if count.Pairs != "" {
		data["database_value_pairs"] = count.Pairs
	}
	if count.FromSelect {
		data["database_values_from_select"] = true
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
