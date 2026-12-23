package toolhost

import (
	"errors"

	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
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
	case shell.Unreadable:
		data["database_unreadable"] = true
		code = DatabaseStateUnverifiedCode
	case shell.Busy:
		data["database_busy"] = true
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
	return &toolrejection.ToolReject{Code: code, Data: data, NoFallback: true}
}

// stoppedAt quotes the script back to its author. A place to continue from is
// exact, so an uncertain commit and a replayed operation have none.
func stoppedAt(data map[string]any, statement *shell.StatementError, reason shell.ErrorKind) {
	if at := statement.At; at.Line > 0 {
		data["database_line"], data["database_text"] = int64(at.Line), at.Text
	}
	resume := statement.Resume
	if resume == nil || reason == shell.Uncertain || reason == shell.AlreadyPublished {
		return
	}
	data["database_resume_line"], data["database_resume_text"] = int64(resume.Line), resume.Text
	if resume.Repeat > 0 {
		data["database_resume_repeat"] = int64(resume.Repeat)
	}
	for fact, set := range map[string]bool{
		"database_resume_saved":     resume.Saved,
		"database_lost_attachments": resume.Lost.Attachments,
		"database_lost_temporary":   resume.Lost.TempTables,
		"database_lost_parameters":  resume.Lost.Parameters,
		"database_lost_rowid":       resume.Lost.InsertedRow,
	} {
		if set {
			data[fact] = true
		}
	}
}

// noteLimitedFiles records the files a completed invocation left out at the
// resource limit and whether any omission came from an unscoped read.
func noteLimitedFiles(limited *tools.DatabaseLimits, result shell.Result) {
	if limited != nil && result.LimitedFiles > 0 {
		limited.Add(result.LimitedFiles, result.LimitedUnscoped)
	}
}
