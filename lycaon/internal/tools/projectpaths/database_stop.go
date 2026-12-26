package projectpaths

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
// A stop that leaves the saved state unverified raises its own code, so it
// stays visible to the person. The code's policy explains the reason.
func DatabaseStop(reason shell.ErrorKind, err error, result shell.Result) *toolrejection.ToolReject {
	var shape *shell.UnsupportedShapeError
	if errors.As(err, &shape) {
		data := map[string]any{"command": "sqlite3"}
		NoteDatabaseShape(data, shape.Reason)
		if shape.Object != "" {
			data["database_objects"] = []string{shape.Object}
		}
		return &toolrejection.ToolReject{Code: policycode.CommandDatabaseShapeUnsupported, Data: data, NoFallback: true}
	}
	var edit *shell.IntentOutcomeError
	if reason == shell.EditRequestRefused && errors.As(err, &edit) {
		return editRequestStop(edit, result)
	}
	data := map[string]any{"command": "sqlite3", "database_commits": int64(len(result.Commits)), "database_partial": result.Partial()}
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
	var conflict *shell.ConflictError
	if errors.As(err, &conflict) {
		data["database_conflict"] = true
		data["database_reason"] = string(shell.Execution)
		if len(conflict.Objects) > 0 {
			data["database_objects"] = slices.Clone(conflict.Objects)
		}
		return &toolrejection.ToolReject{Code: policycode.CommandDatabaseStopped, Data: data, NoFallback: true}
	}
	if reason.IsStopped() || reason.IsStateUnverified() {
		data["database_reason"] = string(reason)
	}
	if reason == shell.BudgetExceeded {
		var limit *shell.Limit
		if errors.As(err, &limit) {
			data["database_limit_seconds"] = int64(limit.Time / time.Second)
			data["database_limit_instructions"] = limit.Instructions
		}
	}
	code := policycode.CommandDatabaseStateUnverified
	if reason.IsStopped() {
		code = policycode.CommandDatabaseStopped
	}
	switch {
	case reason == shell.UnknownName:
		code = policycode.CommandDatabaseNameUnknown
	case reason == shell.EditRequestRefused:
		code = policycode.CommandEditRequestRefused
	case reason == shell.RecordsReadOnly:
		target, _ := shell.RecordsWrite(err)
		data["records_write_target"] = target
		code = policycode.CommandRecordsReadOnly
	case reason == shell.RecordsFilterRequired:
		if missing, ok := shell.RecordsFilter(err); ok {
			data["database_relation"] = string(missing.Relation)
			data["records_required"] = missing.Column
			if r, ok := recordrelations.Lookup(string(missing.Relation)); ok {
				data["records_example"] = r.Example()
			}
		}
		code = policycode.CommandRecordsFilterRequired
	case reason == shell.RecordsNotAvailable:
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
	case reason == shell.RecordsCopyRefused:
		if copyErr, ok := shell.RecordsCopy(err); ok {
			if len(copyErr.Relations) > 0 {
				data["records_read"] = copyErr.Relations
			}
			if copyErr.Target != "" {
				data["records_save_target"] = copyErr.Target
			}
		}
		code = policycode.CommandRecordsCopyRefused
	case reason == shell.RecordsCoded:
		if coded, ok := shell.RecordsCodedReject(err); ok {
			code = coded.RejectCode()
			for k, v := range coded.RejectData() {
				data[k] = v
			}
			// Other tools raise the same codes, so the text asks who did.
			data["database_query"] = true
		}
	}
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
}

// stoppedAt quotes the script back to its author. A place to continue from is
// exact, so an uncertain commit has none, and damaged data cannot be continued.
// A review authorizes the whole command again, not the rest of it.
func stoppedAt(data map[string]any, statement *shell.StatementError, reason shell.ErrorKind) {
	if at := statement.At; at.Line > 0 {
		data["database_line"], data["database_text"] = int64(at.Line), codeSpan(at.Text)
	}
	resume := statement.Resume
	if resume == nil || reason == shell.Uncertain || reason == shell.Recovery || reason == shell.ReviewRequired {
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

// NoteDatabaseShape records which kind of table change cannot be saved.
func NoteDatabaseShape(data map[string]any, reason shell.UnsupportedShapeReason) {
	switch reason {
	case shell.ShapeNullableKey:
		data["database_shape_nullable_key"] = true
	case shell.ShapeWithoutRowIDSchemaChange:
		data["database_shape_without_rowid"] = true
	}
}

// editRequestStop explains a rename or retarget request that did not finish in full.
func editRequestStop(edit *shell.IntentOutcomeError, result shell.Result) *toolrejection.ToolReject {
	data := map[string]any{"command": "sqlite3", "database_commits": int64(len(result.Commits))}
	if edit.PlanID != "" {
		data["edit_request_plan"] = edit.PlanID
	}
	if len(edit.MovedSources) > 0 {
		data["edit_request_moved_files"] = slices.Clone(edit.MovedSources)
	}
	if len(edit.SavedFiles) > 0 {
		data["edit_request_saved_files"] = slices.Clone(edit.SavedFiles)
	}
	if len(edit.UnsavedFiles) > 0 {
		data["edit_request_unsaved_files"] = slices.Clone(edit.UnsavedFiles)
	}
	if len(edit.UnmatchedTargets) > 0 {
		data["edit_request_unmatched_targets"] = slices.Clone(edit.UnmatchedTargets)
	}
	switch edit.Cause() {
	case shell.EditSourceMoved:
		data["edit_request_stale"] = true
	case shell.EditUnmatched:
		data["edit_request_unmatched"] = true
	case shell.EditUnproven:
		data["edit_request_unproven"] = true
	case shell.EditPlanClosed:
		data["edit_request_closed"] = true
	case shell.EditPartial, shell.EditUnfinished:
	}
	return &toolrejection.ToolReject{Code: policycode.CommandEditRequestRefused, Data: data, NoFallback: true}
}
