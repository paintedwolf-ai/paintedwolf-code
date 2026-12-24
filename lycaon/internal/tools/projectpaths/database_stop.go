package projectpaths

import (
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// DatabaseStop attributes only this invocation. No replay or target is
// offered from historical state. The enclosing program owns other effects.
// A stop that leaves the saved state unverified raises its own code, so it
// stays visible to the person.
func DatabaseStop(reason shell.ErrorKind, err error, result shell.Result) *toolrejection.ToolReject {
	data := map[string]any{"command": "sqlite3", "database_kind": string(reason), "database_commits": int64(len(result.Commits)), "database_partial": result.Partial()}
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
	case shell.Unreadable:
		data["database_unreadable"] = true
		code = policycode.CommandDatabaseStateUnverified
	case shell.Busy:
		data["database_busy"] = true
	case shell.SourceChanged:
		data["database_source_changed"] = true
	case shell.Stale, shell.Missing:
		data["database_stale"] = true
		code = policycode.CommandDatabaseStateUnverified
	case shell.Recovery:
		data["database_recovery"] = true
		code = policycode.CommandDatabaseStateUnverified
	case shell.BudgetExceeded:
		data["database_limit"] = true
	case shell.ReviewsFull:
		data["database_reviews_full"] = true
	case shell.ReviewDenied:
		data["database_denied"] = true
	case shell.Admission:
		data["database_admission"] = true
	case shell.Execution:
		data["database_execution"] = true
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
	}
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
}

// stoppedAt quotes the script back to its author. A place to continue from is
// exact, so an uncertain commit and a replayed operation have none.
func stoppedAt(data map[string]any, statement *shell.StatementError, reason shell.ErrorKind) {
	if at := statement.At; at.Line > 0 {
		data["database_line"], data["database_text"] = int64(at.Line), codeSpan(at.Text)
	}
	resume := statement.Resume
	if resume == nil || reason == shell.Uncertain || reason == shell.AlreadyPublished {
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
		data["database_lost_functions"] = strings.Join(lost, ", ")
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
