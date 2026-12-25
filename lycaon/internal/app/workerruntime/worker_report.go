package workerruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// WorkerDeliverySubmission carries the typed values of a worker's result
// submission, independent of any tool handler or tool context.
type WorkerDeliverySubmission struct {
	SessionID        string
	WorkerJobID      string
	Report           workercompletion.WorkerCompletionReport
	ValidateCoverage func(context.Context, *wire.WorkerTask, *wire.CoverageReview) error
}

// DecodeCompleteLeg decodes complete_leg tool arguments and delegates to
// SubmitWorkerDelivery.
func (r *Runtime) DecodeCompleteLeg(ctx context.Context, args map[string]any, tctx tools.ToolContext, validateCoverage func(context.Context, *wire.WorkerTask, *wire.CoverageReview) error) (*wire.WorkerReportAcceptance, error) {
	report, err := workercompletion.DecodeCompleteLegArgs(args)
	if err != nil {
		return nil, err
	}
	return r.SubmitWorkerDelivery(ctx, WorkerDeliverySubmission{
		SessionID:        tctx.Identity.SessionID,
		WorkerJobID:      tctx.Identity.WorkerJobID,
		Report:           report,
		ValidateCoverage: validateCoverage,
	})
}

// SubmitWorkerDelivery is the single submission entry point for accepting a
// worker's result values before settlement. Both complete_leg and non-tool
// delivery callers invoke it directly.
func (r *Runtime) SubmitWorkerDelivery(ctx context.Context, sub WorkerDeliverySubmission) (*wire.WorkerReportAcceptance, error) {
	task, ok := r.Tasks.Lookup(ctx, sub.WorkerJobID)
	if !ok {
		return nil, fmt.Errorf("worker job %q unavailable", sub.WorkerJobID)
	}
	if len(sub.Report.CitedResults) > 0 {
		actor := workerrecords.Actor{SessionID: sub.SessionID, Role: workerrecords.RoleWorker, PrincipalID: sub.SessionID}
		earlier, err := r.Records.EarlierResults(ctx, actor)
		if err != nil && !errors.Is(err, workerrecords.ErrWorkerNotFound) {
			return nil, err
		}
		if err := workercompletion.CheckCitedResults(sub.Report.CitedResults, earlier); err != nil {
			return nil, err
		}
	}
	if sub.Report.LegStatus == "complete" && sub.ValidateCoverage != nil {
		if err := sub.ValidateCoverage(ctx, task, sub.Report.CoverageReview); err != nil {
			return nil, err
		}
	}
	input, err := r.workerReportInput(ctx, task, sub.SessionID, sub.Report)
	if err != nil {
		return nil, err
	}
	return workercompletion.AcceptWorkerReport(ctx, task.ID, input)
}

func (r *Runtime) workerReportInput(ctx context.Context, task *wire.WorkerTask, sessionID string, report workercompletion.WorkerCompletionReport) (workercompletion.WorkerSummaryEvalInput, error) {
	if r.deps.Storage.Sessions == nil || r.deps.Sessions == nil || r.deps.Sessions.Manager == nil {
		return workercompletion.WorkerSummaryEvalInput{}, fmt.Errorf("worker report services unavailable")
	}
	child, err := r.deps.Storage.Sessions.Sessions.Get(ctx, sessionID)
	if err != nil {
		return workercompletion.WorkerSummaryEvalInput{}, err
	}
	if child == nil {
		return workercompletion.WorkerSummaryEvalInput{}, fmt.Errorf("worker session %q unavailable", sessionID)
	}
	if task.ChildSessionID != child.ID || task.ProjectID != child.ProjectID {
		return workercompletion.WorkerSummaryEvalInput{}, fmt.Errorf("worker report identity does not match job %q", task.ID)
	}
	manager := r.deps.Sessions.Manager
	messages, err := manager.Runner.Transcript.GetWorkerJobMessages(ctx, child.ID, task.ID)
	if err != nil {
		return workercompletion.WorkerSummaryEvalInput{}, err
	}
	projectDir, err := manager.Workspace.ActivePath(ctx, child)
	if err != nil {
		return workercompletion.WorkerSummaryEvalInput{}, err
	}
	projectRoots := manager.Workspace.ProjectRoots(ctx, task.ProjectID)
	var workspaceChanges *workercompletion.WorkspaceChangeObservation
	if available, err := session.OverlayWorkspaceAvailable(task); available || err != nil {
		changed, changeErr := session.InspectOverlayChanges(ctx, task, projectRoots, "")
		workspaceChanges = &workercompletion.WorkspaceChangeObservation{Paths: changed, Err: changeErr}
	}
	bounds, err := manager.Workers.WorkerSummaryFinalizeOpts(ctx, child)
	if err != nil {
		return workercompletion.WorkerSummaryEvalInput{}, err
	}
	return workercompletion.WorkerSummaryEvalInput{
		AgentType: task.AgentType, MaxChars: bounds.MaxChars, Report: report,
		ChildSessionID: child.ID, ChildMessages: messages, ProjectDir: projectDir,
		BaseRevision: r.workerBaseRevision(ctx, task, child.ID),
		ProjectRoots: projectRoots, ActiveRootID: child.WorkspaceRootID,
		WorkspaceChanges: workspaceChanges,
		WorkspaceCheck:   bounds.WorkspaceCheck, Ledger: workercloseout.LedgerForMessages(bounds.Ledger, messages),
		Hints: bounds.WorkflowHints, Pipeline: bounds.Pipeline, Reach: toolreach.FromContext(ctx),
	}, nil
}

func (r *Runtime) workerBaseRevision(ctx context.Context, task *wire.WorkerTask, childSessionID string) string {
	if r == nil || r.Records == nil {
		return ""
	}
	if w, err := r.Records.Self(ctx, workerrecords.Actor{
		SessionID:   childSessionID,
		Role:        workerrecords.RoleWorker,
		PrincipalID: childSessionID,
	}); err == nil && strings.TrimSpace(w.BaseSHA) != "" {
		return strings.TrimSpace(w.BaseSHA)
	}
	if task == nil || strings.TrimSpace(task.ID) == "" || strings.TrimSpace(task.ParentSessionID) == "" {
		return ""
	}
	round, ok, err := r.Records.RoundByJob(ctx, task.ID)
	if err != nil || !ok {
		return ""
	}
	parentID := strings.TrimSpace(task.ParentSessionID)
	w, err := r.Records.Worker(ctx, workerrecords.Actor{
		SessionID:   parentID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: parentID,
	}, round.WorkerID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(w.BaseSHA)
}
