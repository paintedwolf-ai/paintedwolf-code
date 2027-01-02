package worker

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnsavedChangesError is a round whose changes are in no checkpoint. Files is where they are instead, and
// Continues says that the worker's next round has them. Inspection says that they could not be listed.
// The underlying storage diagnostics stay in the worker log.
type UnsavedChangesError struct {
	Files      workspace.WorkerFiles
	Continues  bool
	Inspection bool
}

func (e *UnsavedChangesError) Error() string { return "worker changes not saved" }

func (k *keptChanges) describe(renderer ExecuteFailureRenderer, files workspace.WorkerFiles) {
	if k.unsaved == nil || renderer == nil {
		return
	}
	cause := k.unsaved
	if _, missing := errors.AsType[*workspace.MissingRepositoryError](cause); !missing {
		if k.recoveryFolder != "" {
			files = workspace.WorkerFiles{Place: workspace.FilesRecovered, Folder: k.recoveryFolder}
		}
		cause = &UnsavedChangesError{Files: files, Continues: k.held, Inspection: k.changes.Err != nil}
	}
	notice := renderer.RenderExecuteFailure(cause)
	k.notice = &notice
}

// dropUnsaved takes back what a stored result says of its unsaved changes once a later result has them.
func dropUnsaved(result *api.WorkerResult) {
	if result.UnsavedChanges != "" {
		result.Summary = strings.TrimSpace(strings.Replace(result.Summary, result.UnsavedChanges, "", 1))
		result.UnsavedChanges = ""
	}
}

// renameUnsaved replaces what a stored result says of its unsaved changes once they are somewhere else.
func renameUnsaved(renderer ExecuteFailureRenderer, result *api.WorkerResult, files workspace.WorkerFiles) {
	if result.UnsavedChanges == "" || renderer == nil {
		return
	}
	notice := renderer.RenderExecuteFailure(&UnsavedChangesError{Files: files})
	before, after := result.UnsavedChanges, noticeText(&notice)
	result.UnsavedChanges = after
	result.Summary = strings.Replace(result.Summary, before, after, 1)
}

// A caller may have surveyed the folder before the worker stopped. Replace
// those observations without changing the caller's receipts before commit.
func (c RoundChanges) report(previous *api.WorkerChangeReport, saved bool) *api.WorkerChangeReport {
	if !c.observed && c.Err == nil {
		return previous
	}
	var report api.WorkerChangeReport
	if previous != nil {
		report = *previous
	}
	report.WorkspaceDirty = !saved && (len(c.Paths) != 0 || c.gitOnly)
	report.ChangedPaths = slices.Clone(c.Paths)
	report.Changed = c.changed
	switch {
	case c.Err != nil || c.partial:
		markUnread(&report)
	case c.changed == nil && (c.gitOnly || report.WorkspaceDirty):
		// All that changed is known. Without files, only Git refs did.
		report.Changed = summarizePaths(c.Paths)
	}
	report.DiffStat = nil
	report.SettledCheckIds = c.checkIDs
	report.SourceRevision, report.SourceRootDigest = c.source.Revision, c.source.RootDigest
	return &report
}

// markUnread makes report one that workercompletion.ChangesUnread recognizes, whatever paths it names.
func markUnread(report *api.WorkerChangeReport) {
	report.WorkspaceDirty, report.Changed = true, nil
}

// summarizePaths summarizes changes of which only the paths were recorded.
func summarizePaths(paths []string) *api.ChangedPathSummary {
	entries := make([]workercompletion.ChangedEntry, len(paths))
	for i, path := range paths {
		entries[i] = workercompletion.ChangedEntry{Path: path, Kind: workercompletion.ChangedEntryKindFile}
	}
	summary, err := workercompletion.SummarizeChangedEntries(entries, nil)
	if err != nil {
		return nil
	}
	return &summary
}

func (k keptChanges) applyStorageLocations(report *api.WorkerChangeReport) *api.WorkerChangeReport {
	if k.recoveryFolder == "" && k.inWorkspace == "" {
		return report
	}
	if report == nil {
		report = &api.WorkerChangeReport{}
	}
	if k.recoveryFolder != "" {
		report.ChangesInRecoveryFolder = true
	}
	if k.inWorkspace != "" {
		report.ChangesInWorkspace = k.inWorkspace
	}
	return report
}

func (k keptChanges) addRecoveryNotice(result *api.WorkerResult) {
	if notice := k.recoveryNotice(); notice != "" {
		result.UnsavedChanges = notice
		result.Summary = strings.TrimSpace(result.Summary + "\n\n" + notice)
	}
}

func (k keptChanges) recoveryNotice() string {
	return noticeText(k.notice)
}

func noticeText(notice *api.WorkerFailure) string {
	if notice == nil {
		return ""
	}
	return strings.TrimSpace(notice.Message + " " + notice.SuggestedAction)
}

func extractWriteLossDetails(err error) []string {
	if err == nil {
		return nil
	}
	var details []string
	var walk func(error)
	walk = func(e error) {
		if e == nil {
			return
		}
		if loss, ok := e.(*adapter.ReleaseWriteLossError); ok { //nolint:errorlint // The walk below visits each wrapped and joined error itself.
			added := false
			for _, d := range loss.Details {
				if d = strings.TrimSpace(d); d != "" {
					details = append(details, d)
					added = true
				}
			}
			if !added {
				details = append(details, loss.Error())
			}
			return
		}
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			for _, child := range joined.Unwrap() {
				walk(child)
			}
			return
		}
		if unwrapped := errors.Unwrap(e); unwrapped != nil {
			walk(unwrapped)
		}
	}
	walk(err)
	return details
}

func isOnlyWriteLoss(err error) bool {
	if err == nil {
		return false
	}
	var check func(error) (hasLoss, hasOther bool)
	check = func(e error) (bool, bool) {
		if e == nil {
			return false, false
		}
		if _, ok := e.(*adapter.ReleaseWriteLossError); ok { //nolint:errorlint // Every branch of a joined error must be a write loss.
			return true, false
		}
		if joined, ok := e.(interface{ Unwrap() []error }); ok {
			var hasLoss, hasOther bool
			for _, child := range joined.Unwrap() {
				l, o := check(child)
				hasLoss = hasLoss || l
				hasOther = hasOther || o
			}
			return hasLoss, hasOther
		}
		if unwrapped := errors.Unwrap(e); unwrapped != nil {
			return check(unwrapped)
		}
		return false, true
	}
	hasLoss, hasOther := check(err)
	return hasLoss && !hasOther
}

func writeLossWorkerLabel(task *api.WorkerTask) string {
	if task == nil {
		return "This worker"
	}
	if name := strings.TrimSpace(task.WorkerName); name != "" {
		return "Worker " + name
	}
	agent := strings.TrimSpace(task.AgentType)
	id := strings.TrimSpace(task.ID)
	switch {
	case agent != "" && id != "":
		return fmt.Sprintf("Worker %s (%s)", id, agent)
	case id != "":
		return "Worker " + id
	case agent != "":
		return "The " + agent + " worker"
	default:
		return "This worker"
	}
}

func addWriteLossNotice(result *api.WorkerResult, task *api.WorkerTask, ending string, details []string) {
	if result == nil || len(details) == 0 {
		return
	}
	notice := fmt.Sprintf("%s %s, but some of its last changes could not be written to disk (%s).",
		writeLossWorkerLabel(task), ending, strings.Join(details, "; "))
	result.Summary = strings.TrimSpace(result.Summary + "\n\n" + notice)
}
