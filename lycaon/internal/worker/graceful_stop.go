package worker

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

// TerminalNotice publishes a worker cancellation to its parent.
type TerminalNotice interface {
	Terminal(ctx context.Context, parentSessionID, jobID string)
}

// completeGracefulStop closes out a stopped child and returns its result. The
// parent hears of the stop once settlement has committed what follows it.
func (e *LocalWorkerExecutor) completeGracefulStop(
	ctx context.Context,
	task api.WorkerTask,
	child *api.Session,
	cancelReason string,
	finalizeOpts workercloseout.WorkerSummaryFinalizeOpts,
) (api.WorkerResult, error) {
	if e.Sessions == nil || child == nil {
		return api.WorkerResult{}, fmt.Errorf("worker session not configured")
	}

	outcome, err := workercloseout.FinalizeWorkerSummaryForCanceled(ctx, e.Transcripts, e.Prompts, child.ID, cancelReason, finalizeOpts)
	if err != nil {
		return api.WorkerResult{}, err
	}

	report := BuildChangeReport(ctx, task, e.Reports)
	summary := strings.TrimSpace(outcome.Summary)
	if summary == "" {
		summary = cancellationSummary(task, cancelReason, report)
	}
	result := api.WorkerResult{
		Status:          "canceled",
		HintCode:        outcome.HintCode,
		Provenance:      outcome.Provenance,
		PolicyFeedback:  outcome.PolicyFeedback,
		Grounding:       outcome.Grounding,
		ReportEvaluated: outcome.ReportEvaluated,
		Response:        "canceled",
		Summary:         summary,
		ChangeReport:    &report,
	}

	// A report delivered on the stop turn is a partial result; without one
	// the round failed as stopped and the host writes no report for it.
	completionReport := outcome.Report
	if outcome.Status != string(api.WorkerSummaryStatusFailed) {
		if strings.TrimSpace(completionReport.Brief) == "" {
			completionReport.Brief = summary
		}
		completionReport.LegStatus = "partial"
		result.CompletionReport = workercompletion.ReportWire(completionReport)
	}

	return result, nil
}

type WorkerCancellationProjection interface {
	Append(context.Context, string, workeroutcomes.CancellationInput) error
}
type WorkerCancellationRuntime interface {
	StopRuntime(context.Context, string) error
}
