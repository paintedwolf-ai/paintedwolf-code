package workeroutcomes

import (
	"context"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/pkg/api"
)

// delivered returns what the task's job delivered, or nothing.
func (m *Summaries) delivered(ctx context.Context, task *api.WorkerTask) (*workerdeliveries.Delivery, error) {
	if task == nil {
		return nil, nil
	}
	d, found, err := m.deliveries.Get(ctx, task.ID)
	if err != nil || !found {
		return nil, err
	}
	return &d, nil
}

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
	delivery, deliveryErr := m.delivered(ctx, task)
	proof, summaryErr := workercompletion.BuildWorkerCompletionProofWithEntries(messages, delivery, entries, taskSuggestedPaths(task), source)
	if summaryErr != nil {
		changeErr = summaryErr
		observation.Err = summaryErr
	}
	if task != nil && task.Result != nil && task.Result.ChangeReport != nil && task.Result.ChangeReport.ChangesInRecoveryFolder {
		// The branch is gone, so only its result still says what changed.
		report := task.Result.ChangeReport
		proof.ChangedPaths, proof.Changed = report.ChangedPaths, report.Changed
		proof.WorkspaceDirty, proof.ChangesInRecoveryFolder = report.WorkspaceDirty, true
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
	if deliveryErr != nil {
		slog.WarnContext(ctx, "worker delivery unavailable", "error", deliveryErr)
		proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: "The report that the worker delivered could not be read."}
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
