package workeroutcomes

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

// LiveProof is for an unfinished round paused for a decision.
func (m *Summaries) LiveProof(ctx context.Context, task *api.WorkerTask, messages []api.Message, projectDir string) (workercompletion.WorkerCompletionProof, workercompletion.WorkspaceChangeObservation) {
	var entries []workercompletion.ChangedEntry
	var err error
	if m.inspectEntries != nil {
		entries, err = m.inspectEntries(ctx, task, nil)
	}
	var source workercompletion.SourceRevision
	if task != nil && len(entries) > 0 {
		source.Revision, source.RootDigest = m.verification.Revision(ctx, task.WorkspaceRoot)
	}
	proof, summaryErr := workercompletion.BuildWorkerCompletionProofWithEntries(messages, entries, taskSuggestedPaths(task), source)
	if err = errors.Join(err, summaryErr); err != nil {
		proof.WorkspaceDirty = true
	}
	return m.validationProof(ctx, task, projectDir, proof, err)
}

// A terminal worker's folder may already belong to a later round. Only
// the committed observations can tie its receipts to the version checked.
func (m *Summaries) committedProof(ctx context.Context, task *api.WorkerTask, messages []api.Message, projectDir string, report *api.WorkerChangeReport) (workercompletion.WorkerCompletionProof, workercompletion.WorkspaceChangeObservation) {
	proof := workercompletion.BuildWorkerCompletionProof(messages, workercompletion.SourceRevision{})
	var err error
	if report == nil {
		err = errors.New("worker change report unavailable")
	} else {
		proof.ChangedPaths = report.ChangedPaths
		proof.Changed = report.Changed
		proof.WorkspaceDirty = report.WorkspaceDirty
		if report.SourceRevision != "" && report.SourceRootDigest != "" {
			proof.SourceRevision, proof.SourceRootDigest = report.SourceRevision, report.SourceRootDigest
		}
		if (report.WorkspaceDirty || len(report.ChangedPaths) > 0) && report.Changed == nil {
			err = errors.New("worker change details unavailable")
		}
	}
	return m.validationProof(ctx, task, projectDir, proof, err)
}

func (m *Summaries) validationProof(ctx context.Context, task *api.WorkerTask, projectDir string, proof workercompletion.WorkerCompletionProof, changeErr error) (workercompletion.WorkerCompletionProof, workercompletion.WorkspaceChangeObservation) {
	observation := workercompletion.WorkspaceChangeObservation{Paths: proof.ChangedPaths, Err: changeErr}
	command := strings.TrimSpace(m.verification.SourceVerifyCommand(ctx, projectDir))
	proof.DeclaredCommand = &command
	if changeErr != nil {
		slog.WarnContext(ctx, "worker baseline unavailable", "error", changeErr)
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
