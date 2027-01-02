package workeroutcomes

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/verification"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// LiveProof is for an unfinished round paused for a decision.
func (m *Summaries) LiveProof(ctx context.Context, task *api.WorkerTask, messages []api.Message, projectDir string) (workercompletion.WorkerCompletionProof, workercompletion.WorkspaceChangeObservation) {
	var entries []workercompletion.ChangedEntry
	var err error
	if m.inspectEntries != nil {
		entries, err = m.inspectEntries(ctx, task, nil)
	}
	proof, summaryErr := workercompletion.BuildWorkerCompletionProofWithEntries(ctx, messages, nil, entries, workercompletion.SuggestedPaths(task), workercompletion.SourceRevision{})
	if err = errors.Join(err, summaryErr); err != nil {
		proof.WorkspaceDirty = true
	}
	proof, observation := m.validationProof(ctx, task, messages, projectDir, proof, err)
	if _, canCompare := proof.CheckIDs(); task != nil && len(entries) > 0 && canCompare {
		proof.SourceRevision, proof.SourceRootDigest = m.verification.Revision(ctx, task.WorkspaceRoot)
	}
	return proof, observation
}

// delivered returns what the task's job delivered, or nothing.
func (m *Summaries) delivered(ctx context.Context, task *api.WorkerTask) (*workerdeliveries.Delivery, error) {
	if task == nil {
		return nil, nil
	}
	return workerdeliveries.Find(ctx, m.deliveries, task.ID)
}

// A terminal worker's folder may already belong to a later round. Only
// the committed observations can tie its receipts to the version checked.
func (m *Summaries) committedProof(ctx context.Context, task *api.WorkerTask, messages []api.Message, projectDir string, report *api.WorkerChangeReport) (workercompletion.WorkerCompletionProof, workercompletion.WorkspaceChangeObservation) {
	delivery, err := m.delivered(ctx, task)
	proof := workercompletion.BuildWorkerCompletionProof(ctx, messages, delivery, workercompletion.SourceRevision{})
	if err != nil {
		slog.WarnContext(ctx, "worker delivery unavailable", "error", err)
		proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: "What the worker delivered could not be read."}
		return proof, workercompletion.WorkspaceChangeObservation{Err: err}
	}
	if report == nil {
		if !hasOwnFolder(task) {
			// The worker could only read, so there are no changes to check.
			return proof, workercompletion.WorkspaceChangeObservation{Err: workercompletion.ErrNoSettledObservation}
		}
		err = workercompletion.ErrNoSettledObservation
		proof.RoundChanges = workercompletion.RoundChangesUnknown
	} else {
		proof.ChangedPaths = report.ChangedPaths
		proof.Changed = report.Changed
		proof.WorkspaceDirty = report.WorkspaceDirty
		if (report.WorkspaceDirty || len(report.ChangedPaths) > 0) && report.Changed == nil {
			err = workercompletion.ErrNoSettledObservation
			if hasOwnFolder(task) {
				proof.RoundChanges = workercompletion.RoundChangesUnknown
			}
		} else if hasOwnFolder(task) && proof.EffectiveChangedSummary() == nil && !proof.WorkspaceDirty {
			proof.RoundChanges = workercompletion.RoundChangesNone
		}
	}
	if report := unsavedChanges(task); report != nil {
		// The branch is gone or cannot be used, so its result says what changed.
		proof.ChangedPaths, proof.Changed, proof.WorkspaceDirty = report.ChangedPaths, report.Changed, report.WorkspaceDirty
		proof.ChangesInRecoveryFolder, proof.ChangesInWorkspace = report.ChangesInRecoveryFolder, report.ChangesInWorkspace != ""
		switch {
		case workercompletion.ChangesUnread(report):
			proof.RoundChanges = workercompletion.RoundChangesUnknown
		case hasOwnFolder(task) && proof.EffectiveChangedSummary() == nil && !proof.WorkspaceDirty:
			proof.RoundChanges = workercompletion.RoundChangesNone
		default:
			proof.RoundChanges = ""
		}
		return proof.WithSettledChecks(report), workercompletion.WorkspaceChangeObservation{Paths: report.ChangedPaths}
	}
	proof, observation := m.validationProof(ctx, task, messages, projectDir, proof, err)
	return proof.WithSettledChecks(report), observation
}

// hasOwnFolder also answers yes when the kind is not known: only a stored read-only
// place says that the worker had no folder to change.
func hasOwnFolder(task *api.WorkerTask) bool {
	switch workerrecords.WorkspaceKindOf(task) {
	case api.WorkerWorkspaceKindProject, api.WorkerWorkspaceKindReviewedState:
		return false
	case api.WorkerWorkspaceKindOwnFolder, api.WorkerWorkspaceKindUnreadable:
		return true
	}
	return true
}

func (m *Summaries) validationProof(ctx context.Context, task *api.WorkerTask, messages []api.Message, projectDir string, proof workercompletion.WorkerCompletionProof, changeErr error) (workercompletion.WorkerCompletionProof, workercompletion.WorkspaceChangeObservation) {
	observation := workercompletion.WorkspaceChangeObservation{Paths: proof.ChangedPaths, Err: changeErr}
	if changeErr != nil {
		slog.WarnContext(ctx, "worker baseline unavailable", "error", changeErr)
		proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: "Workspace changes could not be determined from the worker baseline."}
		return proof, observation
	}
	command := strings.TrimSpace(m.verification.SourceVerifyCommand(ctx, projectDir))
	proof.DeclaredCommand = &command
	if task == nil {
		return proof, observation
	}
	runs, err := m.verification.WorkerSourceRuns(ctx, task.ChildSessionID)
	if err != nil {
		slog.WarnContext(ctx, "worker validation evidence unavailable", "session_id", task.ChildSessionID, "error", err)
		proof.Verification = &verification.Assessment{Method: verification.Blocked, Reason: "Validation results could not be loaded; their outcome is unavailable."}
		return proof, observation
	}
	return proof.WithJobSourceRuns(task.ID, messages, runs), observation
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
