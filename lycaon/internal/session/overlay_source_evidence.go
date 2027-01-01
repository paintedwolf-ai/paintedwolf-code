package session

import (
	"context"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// OverlaySourceProofWithWorkspaces binds worker receipts to the overlay's current source content and
// invalidates receipts made stale by observed trunk changes, watcher overflow, or incomplete attribution
// using the scoped tracker owned by workspaces.
func OverlaySourceProofWithWorkspaces(
	ctx context.Context,
	workspaces *workerworkspace.Service,
	task *api.WorkerTask,
	childMessages []api.Message,
	delivery *workerdeliveries.Delivery,
	runs []workercompletion.WorkerInvocationReceipt,
	declaredCommand string,
	current workercompletion.SourceRevision,
) (workercompletion.WorkerCompletionProof, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	entries, err := InspectOverlayChangedEntries(ctx, task, nil, "")
	if err != nil {
		return workercompletion.WorkerCompletionProof{}, err
	}
	proof, err := workercompletion.BuildWorkerCompletionProofWithEntries(ctx, childMessages, delivery, entries, workercompletion.SuggestedPaths(task), current)
	if err != nil {
		return workercompletion.WorkerCompletionProof{}, err
	}
	declaredCommand = strings.TrimSpace(declaredCommand)
	proof.DeclaredCommand = &declaredCommand
	return observeWorkerChecks(workspaces, task, proof.WithSourceRuns(runs)), nil
}

// OverlaySourceProofForEntries assesses the same inspected changes as the merge preview.
func OverlaySourceProofForEntries(
	ctx context.Context,
	workspaces *workerworkspace.Service,
	task *api.WorkerTask,
	entries []workercompletion.ChangedEntry,
	childMessages []api.Message,
	delivery *workerdeliveries.Delivery,
	runs []workercompletion.WorkerInvocationReceipt,
	declaredCommand string,
	checkpointID string,
) (workercompletion.WorkerCompletionProof, error) {
	proof, err := workercompletion.BuildWorkerCompletionProofWithEntries(ctx, childMessages, delivery, entries, workercompletion.SuggestedPaths(task), workercompletion.SourceRevision{})
	if err != nil {
		return workercompletion.WorkerCompletionProof{}, err
	}
	declaredCommand = strings.TrimSpace(declaredCommand)
	proof.DeclaredCommand = &declaredCommand
	proof = proof.WithJobSourceRuns(task.ID, childMessages, runs)
	// A tracker can invalidate a check on a trunk change, but cannot certify
	// private edits made after the check in a mutable folder.
	if checkpointID != "" && task.Result != nil && task.Result.ChangeReport != nil && !task.Result.ChangeReport.WorkspaceDirty {
		proof = proof.WithSettledChecks(task.Result.ChangeReport)
	}
	return observeWorkerChecks(workspaces, task, proof), nil
}

func observeWorkerChecks(workspaces *workerworkspace.Service, task *api.WorkerTask, proof workercompletion.WorkerCompletionProof) workercompletion.WorkerCompletionProof {
	if workspaces != nil {
		tracker, checkpointID := workspaces.TrackerForSession(task.ID, task.ChildSessionID, task.WorkspaceRoot, task.WorkspacePath)
		if tracker != nil {
			return proof.WithObservationFreshness(func(checkID string) bool {
				check, found := workspaces.BindingForCheck(task.ID, task.ChildSessionID, task.WorkspaceRoot, checkID)
				return found && check.ReceiptID == checkID && !tracker.EvaluateReceiptFreshness(check, checkpointID).Stale
			})
		}
	}
	return proof
}

// OverlaySourceProofForWorkspaces returns a SourceProof function bound to the scoped workspaces service.
func OverlaySourceProofForWorkspaces(
	workspaces *workerworkspace.Service,
) func(context.Context, *api.WorkerTask, []workercompletion.WorkerInvocationReceipt, string, workercompletion.SourceRevision) (workercompletion.WorkerCompletionProof, error) {
	return func(ctx context.Context, task *api.WorkerTask, runs []workercompletion.WorkerInvocationReceipt, declaredCommand string, current workercompletion.SourceRevision) (workercompletion.WorkerCompletionProof, error) {
		return OverlaySourceProofWithWorkspaces(ctx, workspaces, task, nil, nil, runs, declaredCommand, current)
	}
}
