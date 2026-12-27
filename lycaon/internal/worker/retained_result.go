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

// Keep the caller's report intact until the terminal transition commits.
func (k keptChanges) report(result api.WorkerResult) api.WorkerResult {
	if k.unsaved == nil {
		return result
	}
	var report api.WorkerChangeReport
	if result.ChangeReport != nil {
		report = *result.ChangeReport
	}
	report.WorkspaceDirty = true
	if len(k.changes.Paths) > 0 {
		paths := slices.Concat(report.ChangedPaths, k.changes.Paths)
		slices.Sort(paths)
		report.ChangedPaths = slices.Compact(paths)
	}
	result.ChangeReport = &report
	if notice := k.notice; notice != nil && notice.Message != "" {
		result.Summary = strings.TrimSpace(result.Summary + "\n\n" + recoveryNotice(notice))
	}
	return result
}

func recoveryNotice(failure *api.WorkerFailure) string {
	return strings.TrimSpace(failure.Message + " " + failure.SuggestedAction)
}
