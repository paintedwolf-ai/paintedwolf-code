package workerruntime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// CheckDelivery decides whether a worker's report, given as the arguments of a
// deliveries row, is acceptable. It records nothing.
func (r *Runtime) CheckDelivery(ctx context.Context, args map[string]any, tctx tools.ToolContext, validateCoverage func(context.Context, *wire.WorkerTask, *wire.CoverageReview) error) (*wire.WorkerReportAcceptance, error) {
	report, err := workercompletion.DecodeReport(args)
	if err != nil {
		return nil, err
	}
	task, ok := r.Tasks.Lookup(ctx, tctx.Identity.WorkerJobID)
	if !ok {
		return nil, fmt.Errorf("worker job %q unavailable", tctx.Identity.WorkerJobID)
	}
	var preRefusals []error
	if report.LegStatus == "complete" && validateCoverage != nil {
		if err := validateCoverage(ctx, task, report.CoverageReview); err != nil {
			if !isDeliveryRefusal(err) {
				return nil, err
			}
			preRefusals = append(preRefusals, err)
		}
	}
	input, err := r.workerReportInput(ctx, task, tctx, report)
	if err != nil {
		return nil, err
	}
	if len(report.CitedResults) > 0 {
		actor := workerrecords.Actor{SessionID: tctx.Identity.SessionID, Role: workerrecords.RoleWorker, PrincipalID: tctx.Identity.SessionID}
		earlier, err := r.Records.EarlierResults(ctx, actor)
		if err != nil && !errors.Is(err, workerrecords.ErrWorkerNotFound) {
			return nil, err
		}
		settled, observed, err := workercompletion.SettleCitedResults(report.CitedResults, earlier, input.ChildMessages)
		if err != nil {
			if !isDeliveryRefusal(err) {
				return nil, err
			}
			preRefusals = append(preRefusals, err)
		} else {
			input.Report.CitedResults, input.CitedRoundObservations = settled, observed
		}
	}
	accepted, acceptErr := workercompletion.AcceptWorkerReport(ctx, task.ID, input)
	if acceptErr != nil {
		if len(preRefusals) == 0 {
			return nil, acceptErr
		}
		return nil, combineDeliveryRefusals(append(preRefusals, acceptErr))
	}
	if len(preRefusals) > 0 {
		return nil, combineDeliveryRefusals(preRefusals)
	}
	return accepted, nil
}

func isDeliveryRefusal(err error) bool {
	if _, ok := guidance.RefusalFromError(err); ok {
		return true
	}
	return toolrejection.AsToolReject(err) != nil
}

func combineDeliveryRefusals(errs []error) error {
	if len(errs) == 1 {
		return errs[0]
	}
	var primary *guidance.Refusal
	var parts []string
	for _, err := range errs {
		if r, ok := guidance.RefusalFromError(err); ok {
			if primary == nil {
				primary = r
			}
			if msg := strings.TrimSpace(r.Error()); msg != "" {
				parts = append(parts, msg)
			}
			continue
		}
		if msg := strings.TrimSpace(err.Error()); msg != "" {
			parts = append(parts, msg)
		}
	}
	if primary != nil {
		return guidance.NewRefusal(primary.Code(), strings.Join(parts, "\n\n")).WithCause(primary.Unwrap())
	}
	return errs[0]
}

func (r *Runtime) workerReportInput(ctx context.Context, task *wire.WorkerTask, tctx tools.ToolContext, report workercompletion.WorkerCompletionReport) (workercompletion.WorkerSummaryEvalInput, error) {
	if r.deps.Storage == nil || r.deps.Storage.Sessions == nil || r.deps.Sessions == nil || r.deps.Sessions.Manager == nil {
		return workercompletion.WorkerSummaryEvalInput{}, fmt.Errorf("worker report services unavailable")
	}
	child, err := r.deps.Storage.Sessions.Sessions.Get(ctx, tctx.Identity.SessionID)
	if err != nil {
		return workercompletion.WorkerSummaryEvalInput{}, err
	}
	if child == nil {
		return workercompletion.WorkerSummaryEvalInput{}, fmt.Errorf("worker session %q unavailable", tctx.Identity.SessionID)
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
	projectRoots, err := manager.Workspace.ProjectRoots(ctx, task.ProjectID)
	if err != nil {
		return workercompletion.WorkerSummaryEvalInput{}, err
	}
	var checkout []projectroot.RootRef
	var workspaceChanges *workercompletion.WorkspaceChangeObservation
	if task.WorkspaceRoot != "" {
		changed, changeErr := session.InspectOverlayChanges(ctx, task, projectRoots, "")
		// Without the copy's record only what the round displayed can be cited.
		checkout, _ = workspace.BranchRootAddresses(task.WorkspaceRoot)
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
		ProjectRoots: projectRoots, ActiveRootID: child.WorkspaceRootID, Checkout: checkout,
		WorkspaceChanges: workspaceChanges,
		WorkspaceCheck:   bounds.WorkspaceCheck, Ledger: workercloseout.LedgerForMessages(bounds.Ledger, messages),
		SessionLedger: bounds.Ledger,
		Hints:         bounds.WorkflowHints, Pipeline: bounds.Pipeline, Reach: toolreach.FromContext(ctx),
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
	w, err := r.Records.WorkerIdentity(ctx, workerrecords.Actor{
		SessionID:   parentID,
		Role:        workerrecords.RoleCoordinator,
		PrincipalID: parentID,
	}, round.WorkerID)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(w.BaseSHA)
}
