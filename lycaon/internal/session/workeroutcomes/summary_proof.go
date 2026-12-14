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
		entries = workercompletion.ChangedEntriesFromPaths(changed)
	}
	observation := workercompletion.WorkspaceChangeObservation{Paths: changed, Err: changeErr}
	var source workercompletion.SourceRevision
	if task != nil && len(changed) > 0 {
		source.Revision, source.RootDigest = m.verification.Revision(ctx, task.WorkspaceRoot)
	}
	proof := workercompletion.BuildWorkerCompletionProofWithEntries(messages, entries, taskSuggestedPaths(task), source)
	var command, declaredRuntime string
	if rr, ok := m.verification.(interface {
		SourceVerifyRecipe(context.Context, string) (string, string)
	}); ok {
		command, declaredRuntime = rr.SourceVerifyRecipe(ctx, projectDir)
		command = strings.TrimSpace(command)
		declaredRuntime = strings.TrimSpace(declaredRuntime)
	} else {
		command = strings.TrimSpace(m.verification.SourceVerifyCommand(ctx, projectDir))
	}
	proof.DeclaredCommand = &command
	proof.DeclaredPythonRuntime = declaredRuntime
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

func taskSuggestedPaths(task *api.WorkerTask) []string {
	if task == nil {
		return nil
	}
	if paths := task.EffectiveScope().Paths; len(paths) > 0 {
		return paths
	}
	return task.Files
}
