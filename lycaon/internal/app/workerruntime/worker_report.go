package workerruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerdeliveries"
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

// DecodeCompleteLeg accepts a report given as complete_leg arguments and records
// it as what the job delivered.
func (r *Runtime) DecodeCompleteLeg(ctx context.Context, args map[string]any, tctx tools.ToolContext, validateCoverage func(context.Context, *wire.WorkerTask, *wire.CoverageReview) error) (*wire.WorkerReportAcceptance, error) {
	report, err := r.CheckCompleteLeg(ctx, args, tctx, validateCoverage)
	if err != nil {
		return nil, err
	}
	err = r.deps.Storage.Sessions.Deliveries.Accept(ctx, workerdeliveries.Delivery{JobID: report.WorkerID, Report: report, ToolCallID: tctx.Identity.ToolCallID})
	if err != nil {
		return nil, err
	}
	return report, nil
}

// CheckCompleteLeg decides whether a report given as complete_leg arguments is
// acceptable. It records nothing.
func (r *Runtime) CheckCompleteLeg(ctx context.Context, args map[string]any, tctx tools.ToolContext, validateCoverage func(context.Context, *wire.WorkerTask, *wire.CoverageReview) error) (*wire.WorkerReportAcceptance, error) {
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

// SubmitWorkerDelivery decides whether a worker's result is acceptable, for the
// complete_leg tool and for a deliveries row.
func (r *Runtime) SubmitWorkerDelivery(ctx context.Context, sub WorkerDeliverySubmission) (*wire.WorkerReportAcceptance, error) {
	task, ok, err := r.Tasks.ReadTask(ctx, sub.WorkerJobID)
	if err != nil {
		return nil, fmt.Errorf("read worker job %q: %w", sub.WorkerJobID, err)
	}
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
	if session.OverlayWorkspaceAvailable(task) {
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
