package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ChangeReportDeps loads host observations for worker reports.
type ChangeReportDeps struct {
	Messages func(ctx context.Context, childSessionID string) ([]api.Message, error)
}

// A concurrent stop may have already observed and released the workspace.
func copyCanceledResult(task *api.WorkerTask, result *api.WorkerResult) bool {
	if result == nil || task.Status != api.WorkerStatusCanceled || task.Result == nil || task.Result.ChangeReport == nil {
		return false
	}
	*result = *task.Result
	return true
}

func hostCancellationResultForStop(ctx context.Context, task *jobstate.StoppableTask, reason string, deps ChangeReportDeps) api.WorkerResult {
	return hostCancellationResult(ctx, *stoppableTaskView(task), reason, deps)
}

func stoppableTaskView(task *jobstate.StoppableTask) *api.WorkerTask {
	if task == nil {
		return nil
	}
	return &api.WorkerTask{
		ID:              task.ID,
		ProjectID:       task.ProjectID,
		ParentSessionID: task.ParentSessionID,
		ChildSessionID:  task.ChildSessionID,
		AgentType:       task.AgentType,
		WorkflowRunID:   task.WorkflowRunID,
		WorkflowPhase:   task.WorkflowPhase,
		WorkflowWorkID:  task.WorkflowWorkID,
		WorkerRecordID:  task.WorkerRecordID,
		ExecutionTarget: task.ExecutionTarget,
		Status:          task.Status,
		ClaimedBy:       task.ClaimedBy,
		ClaimToken:      task.ClaimToken,
		Attempt:         task.Attempt,
		WorkspacePath:   task.WorkspacePath,
		WorkspaceRootID: task.WorkspaceRootID,
		WorkerFolders:   api.WorkerFolders{WorkspaceRoot: task.WorkspaceRoot, WorkspaceOverlayPath: task.WorkspaceOverlayPath, WorkspaceBaselinePath: task.WorkspaceBaselinePath},
		OverlayID:       task.OverlayID,
		Files:           task.Files,
		Result:          task.Result,
		Error:           task.Error,
	}
}

func hostCancellationResult(ctx context.Context, task api.WorkerTask, reason string, deps ChangeReportDeps) api.WorkerResult {
	var result api.WorkerResult
	if copyCanceledResult(&task, &result) {
		return result
	}
	// A mutable folder is inspected under the settlement lock. Until that
	// happens only the receipts are known.
	var report api.WorkerChangeReport
	if inspect, err := needsRoundInspection(&task); err != nil || inspect {
		proof := workercompletion.BuildWorkerCompletionProof(ctx, deps.messages(ctx, task.ChildSessionID), nil, workercompletion.SourceRevision{})
		report = api.WorkerChangeReport{
			SurveyTools:  proof.SurveyTools,
			ReceiptCount: proof.ReceiptCount, WorkspaceDirty: true,
		}
	} else {
		report = BuildChangeReport(ctx, task, deps)
	}
	return api.WorkerResult{
		Status: "canceled", Response: "canceled",
		Summary: cancellationSummary(task, reason, report), ChangeReport: &report,
	}
}

func (deps ChangeReportDeps) messages(ctx context.Context, sessionID string) []api.Message {
	if deps.Messages != nil && strings.TrimSpace(sessionID) != "" {
		if msgs, err := deps.Messages(ctx, sessionID); err == nil {
			return msgs
		}
	}
	return nil
}

// BuildChangeReport compiles a worker's host-observed changes.
func BuildChangeReport(ctx context.Context, task api.WorkerTask, deps ChangeReportDeps) api.WorkerChangeReport {
	childMessages := deps.messages(ctx, task.ChildSessionID)
	entries, inspectErr := session.InspectOverlayChangedEntries(ctx, &task, nil, "")
	proof, summaryErr := workercompletion.BuildWorkerCompletionProofWithEntries(ctx,
		childMessages,
		nil,
		entries,
		workercompletion.SuggestedPaths(&task),
		workercompletion.SourceRevision{},
	)
	if summaryErr != nil {
		inspectErr = summaryErr
	}
	var changed *api.ChangedPathSummary
	if proof.Changed != nil && !proof.Changed.Empty() {
		changed = proof.Changed.Clone()
	}
	return api.WorkerChangeReport{
		ChangedPaths:   append([]string(nil), proof.ChangedPaths...),
		Changed:        changed,
		WorkspaceDirty: proof.WorkspaceDirty || (inspectErr != nil && task.EffectiveScope().IsWrite()),
		SurveyTools:    append([]string(nil), proof.SurveyTools...),
		ReceiptCount:   proof.ReceiptCount,
	}
}

// SourceEvidenceContext loads the checks compared with a saved worker result.
type SourceEvidenceContext struct {
	// Workspaces owns the observation trackers that invalidate receipts made stale by source changes.
	// Without it no receipt can be proved current, so evidence is unmet.
	Workspaces      *workerworkspace.Service
	DeclaredCommand func(context.Context, *api.WorkerTask) string
	JobMessages     func(context.Context, string, string) ([]api.Message, error)
	SourceRuns      func(context.Context, string) ([]workercompletion.WorkerInvocationReceipt, error)
	// Deliveries finds the report a job delivered. Without it no report counts
	// as evidence.
	Deliveries workerdeliveries.Reader
}

func (g SourceEvidenceContext) delivery(ctx context.Context, task *api.WorkerTask) (*workerdeliveries.Delivery, error) {
	if g.Deliveries == nil {
		return nil, nil
	}
	return workerdeliveries.Find(ctx, g.Deliveries, task.ID)
}

func (g SourceEvidenceContext) command(ctx context.Context, task *api.WorkerTask) string {
	if g.DeclaredCommand == nil {
		return ""
	}
	return g.DeclaredCommand(ctx, task)
}

// StopDeps is what stopping a worker runs on.
type StopDeps struct {
	Cancel *CancelService
	// Workers decides what stopping a worker means.
	Workers *workerops.Service
}
