package worker

import (
	"errors"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// UnsavedChangesError identifies the recovery folder and the step that failed.
// The underlying storage diagnostics stay in the worker log.
type UnsavedChangesError struct {
	Folder     string
	Inspection bool
}

func (e *UnsavedChangesError) Error() string { return "worker changes not saved" }

func (k *keptChanges) describe(renderer ExecuteFailureRenderer, folder string) {
	if k.unsaved == nil || renderer == nil {
		return
	}
	cause := k.unsaved
	if _, missing := errors.AsType[*workspace.MissingRepositoryError](cause); !missing {
		cause = &UnsavedChangesError{Folder: folder, Inspection: k.changes.Err != nil}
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
	if !k.inRecoveryFolder && k.inWorkspace == "" {
		return report
	}
	if report == nil {
		report = &api.WorkerChangeReport{}
	}
	if k.inRecoveryFolder {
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
