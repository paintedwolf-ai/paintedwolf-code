package workeroutcomes

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Summaries) Proof(ctx context.Context, task *api.WorkerTask, messages []api.Message, projectDir string) (workercompletion.WorkerCompletionProof, workercompletion.WorkspaceChangeObservation) {
	var (
		entries   []workercompletion.ChangedEntry
		changed   []string
		changeErr error
	)
	if m.inspectEntries != nil {
		entries, changeErr = m.inspectEntries(ctx, task, nil)
		if len(entries) > 0 {
			changed = make([]string, 0, len(entries))
			for _, e := range entries {
				changed = append(changed, e.Path)
			}
		}
	} else if m.inspectChanges != nil {
		changed, changeErr = m.inspectChanges(ctx, task, nil)
		entries = make([]workercompletion.ChangedEntry, 0, len(changed))
		for _, p := range changed {
			entries = append(entries, workercompletion.ChangedEntry{Path: p, Kind: workercompletion.ChangedEntryKindFile})
		}
	}
	observation := workercompletion.WorkspaceChangeObservation{Paths: changed, Err: changeErr}
	var source workercompletion.SourceRevision
	if task != nil && len(changed) > 0 {
		source.Revision, source.RootDigest = m.verification.Revision(ctx, task.WorkspaceRoot)
	}
	proof, summaryErr := workercompletion.BuildWorkerCompletionProofWithEntries(messages, entries, taskSuggestedPaths(task), source)
	if summaryErr != nil {
		changeErr = summaryErr
		observation.Err = summaryErr
	}
	if report := unsavedChanges(task); report != nil {
		// The branch is gone or cannot be used, so its result says what changed.
		proof.ChangedPaths, proof.Changed, proof.WorkspaceDirty = report.ChangedPaths, report.Changed, report.WorkspaceDirty
		proof.ChangesInRecoveryFolder, proof.ChangesInWorkspace = report.ChangesInRecoveryFolder, report.ChangesInWorkspace != ""
		return proof, workercompletion.WorkspaceChangeObservation{Paths: report.ChangedPaths}
	}
	command := strings.TrimSpace(m.verification.SourceVerifyCommand(ctx, projectDir))
	proof.DeclaredCommand = &command
	if changeErr != nil {
		slog.WarnContext(ctx, "worker baseline unavailable", "error", changeErr)
		proof.WorkspaceDirty = true
		proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: "Workspace changes could not be determined from the worker baseline."}
		return proof, observation
	}
	if task == nil {
		return proof, observation
	}
	runs, err := m.verification.WorkerSourceRuns(ctx, task.ChildSessionID)
	if err != nil {
		slog.WarnContext(ctx, "worker validation evidence unavailable", "session_id", task.ChildSessionID, "error", err)
		proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: "Validation results could not be loaded; their outcome is unavailable."}
		return proof, observation
	}
	return proof.WithSourceRuns(runs), observation
}

// unsavedChanges returns the report of a round whose changes are not in its result, or nil.
func unsavedChanges(task *api.WorkerTask) *api.WorkerChangeReport {
	if task == nil || task.Result == nil || task.Result.ChangeReport == nil {
		return nil
	}
	if report := task.Result.ChangeReport; report.ChangesInRecoveryFolder || report.ChangesInWorkspace != "" {
		return report
	}
	return nil
}

func taskSuggestedPaths(task *api.WorkerTask) []string {
	if task == nil {
		return nil
	}
	if paths := task.EffectiveScope().Paths; len(paths) > 0 {
		return paths
	}
	return task.Files
}
