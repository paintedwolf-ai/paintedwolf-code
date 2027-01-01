package worker

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnsavedChangesError names the folder that holds the changes and the step that failed.
// Recovered says that it is in the recovery folder and not the worker's own. Moving says the same of
// a folder that the changes are still to be moved to, which a later start does if it fails now.
// The underlying storage diagnostics stay in the worker log.
type UnsavedChangesError struct {
	Folder      string
	Inspection  bool
	FolderFound bool
	Recovered   bool
	Moving      bool
}

func (e *UnsavedChangesError) Error() string { return "worker changes not saved" }

func (k *keptChanges) describe(renderer ExecuteFailureRenderer, folder string, moving bool) {
	if k.unsaved == nil || renderer == nil {
		return
	}
	cause := k.unsaved
	if _, missing := errors.AsType[*workspace.MissingRepositoryError](cause); !missing {
		recovered := k.recoveryFolder != ""
		if recovered {
			folder, moving = k.recoveryFolder, false
		}
		inspection := k.changes.Err != nil
		folderFound := !inspection
		if inspection && strings.TrimSpace(folder) != "" {
			if info, err := os.Stat(folder); err == nil && info.IsDir() {
				folderFound = true
			}
		}
		cause = &UnsavedChangesError{Folder: folder, Inspection: inspection, FolderFound: folderFound, Recovered: recovered, Moving: moving}
	}
	notice := renderer.RenderExecuteFailure(cause)
	k.notice = &notice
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
	report.WorkspaceDirty = c.Err != nil || (!saved && (len(c.Paths) != 0 || c.gitOnly))
	report.ChangedPaths = slices.Clone(c.Paths)
	report.Changed = c.changed
	report.DiffStat = nil
	report.SettledCheckIds = c.checkIDs
	report.SourceRevision, report.SourceRootDigest = c.source.Revision, c.source.RootDigest
	return &report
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
	if k.notice == nil {
		return ""
	}
	return strings.TrimSpace(k.notice.Message + " " + k.notice.SuggestedAction)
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
