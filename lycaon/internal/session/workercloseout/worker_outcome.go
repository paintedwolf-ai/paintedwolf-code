// Package workercloseout resolves accepted reports and interrupted worker exits.
package workercloseout

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

type WorkerSummaryFinalizeOpts struct {
	hostTurns HostTurnRunner
	// WorkerJobID scopes every transcript read.
	WorkerJobID      string
	MaxChars         int
	WorkflowHints    *guidance.HintConfig
	RenderWorkerKick WorkerKickRenderer
	// NextRequestReader projects a child session's next model request.
	NextRequestReader func(ctx context.Context, sessionID string, history []api.Message) (prompts.Reader, error)
	ProjectDir        string
	ProjectRoots      []projectroot.RootRef
	ActiveRootID      string
	AgentType         string
	WorkspaceCheck    workercompletion.WorkspaceChangeChecker
	// RecordedChanges reads what source history holds for a job of this worker.
	RecordedChanges func(ctx context.Context, jobID string) workercompletion.RecordedChanges
	Ledger          guidance.EvidenceLedgerReader
	// Pipeline is required for blocking worker.report_check Decisions.
	Pipeline        *oar.GuardPipeline
	DecisionPending func(ctx context.Context, childSessionID string) bool
	// Reach is what the worker's latest turn could call; none
	// after a restart, when no live turn result exists.
	Reach toolreach.Request
	// SpendLimitReached marks a round fenced at the armed spend limit.
	SpendLimitReached bool
}

func (o WorkerSummaryFinalizeOpts) childRequestReader(ctx context.Context, resolver WorkerSummaryResolver, childSessionID string) (prompts.Reader, error) {
	if o.NextRequestReader == nil {
		return prompts.Reader{}, fmt.Errorf("next request reader not configured")
	}
	messages, err := loadChildMessages(ctx, resolver, childSessionID)
	if err != nil {
		return prompts.Reader{}, err
	}
	return o.NextRequestReader(ctx, childSessionID, messages)
}

func (o WorkerSummaryFinalizeOpts) decisionPending(ctx context.Context, childSessionID string) bool {
	return o.DecisionPending != nil && o.DecisionPending(ctx, childSessionID)
}

type WorkerSummaryFinalizeBounds interface {
	WorkerSummaryFinalizeOpts(ctx context.Context, child *api.Session) (WorkerSummaryFinalizeOpts, error)
}

// WorkerSummaryOutcome is the host-resolved parent-visible worker completion.
type WorkerSummaryOutcome struct {
	Status         string
	Summary        string
	Report         workercompletion.WorkerCompletionReport
	HintCode       string
	PolicyFeedback *api.WorkerPolicyFeedback
	Grounding      *api.CitationGrounding
	// ReportEvaluated is set when closeout evaluated the report.
	ReportEvaluated bool
	Provenance      string
}

// HostTurnRunner runs closeout and synthesis after the primary worker Prompt.
type HostTurnRunner interface {
	PromptHostTurn(ctx context.Context, sessionID string, origin store.PromptSubmissionOrigin, text string) (*promptresult.Result, error)
}

type WorkerSummaryResolver interface {
	GetWorkerJobMessages(ctx context.Context, sessionID, workerJobID string) ([]api.Message, error)
}

func FinalizeWorkerSummaryForChild(
	ctx context.Context,
	resolver WorkerSummaryResolver,
	hostTurns HostTurnRunner,
	childSessionID, agentType string,
	opts WorkerSummaryFinalizeOpts,
) (outcome WorkerSummaryOutcome, err error) {
	opts.hostTurns = hostTurns
	childSessionID = strings.TrimSpace(childSessionID)
	ctx = workercontext.WithJob(ctx, opts.WorkerJobID)
	opts = scopeWorkerFinalizeLedger(resolver, opts)
	defer func() {
		// A closeout prompt can itself request a decision.
		if err == nil && opts.decisionPending(ctx, childSessionID) {
			outcome = WorkerSummaryOutcome{Status: string(api.WorkerSummaryStatusNeedsDecision), Provenance: "decision_pending"}
		}
	}()

	// An open decision parks the worker run.
	if opts.decisionPending(ctx, childSessionID) {
		return WorkerSummaryOutcome{
			Status:     string(api.WorkerSummaryStatusNeedsDecision),
			Provenance: "decision_pending",
		}, nil
	}

	var msgs []api.Message
	if resolver != nil {
		loaded, err := loadChildMessages(ctx, resolver, childSessionID)
		if err != nil {
			return WorkerSummaryOutcome{}, fmt.Errorf("load worker finalization transcript: %w", err)
		}
		msgs = loaded
	}
	if accepted, _, ok := workercompletion.AcceptedWorkerReport(msgs, opts.WorkerJobID); ok {
		return acceptedWorkerOutcome(accepted), nil
	}
	return missingReportOutcome(ctx, childSessionID, agentType, msgs, opts)
}

func FinalizeWorkerSummaryForCanceled(
	ctx context.Context,
	resolver WorkerSummaryResolver,
	hostTurns HostTurnRunner,
	childSessionID, cancelReason string,
	opts WorkerSummaryFinalizeOpts,
) (WorkerSummaryOutcome, error) {
	opts.hostTurns = hostTurns
	childSessionID = strings.TrimSpace(childSessionID)
	cancelReason = strings.TrimSpace(cancelReason)
	ctx = workercontext.WithJob(ctx, opts.WorkerJobID)
	opts = scopeWorkerFinalizeLedger(resolver, opts)

	if resolver != nil {
		messages, err := loadChildMessages(ctx, resolver, childSessionID)
		if err != nil {
			return WorkerSummaryOutcome{}, fmt.Errorf("load canceled worker transcript: %w", err)
		}
		if accepted, _, ok := workercompletion.AcceptedWorkerReport(messages, opts.WorkerJobID); ok {
			return canceledWorkerOutcome(acceptedWorkerOutcome(accepted), cancelReason), nil
		}
	}

	if resolver != nil {
		kickData := map[string]any{"cancel_reason": cancelReason}
		reader, rErr := opts.childRequestReader(ctx, resolver, childSessionID)
		if rErr != nil {
			slog.WarnContext(ctx, "worker cancel closeout reader", "session_id", childSessionID, "error", rErr)
		}
		closeout := RenderWorkerKick(ctx, opts.RenderWorkerKick, reader, anchor.InformRenderFor(ctx, anchor.WorkerCancelCloseout, anchor.MatchContext{Surface: "worker", SessionID: childSessionID}), kickData)
		if closeout != "" {
			if _, err := opts.hostTurns.PromptHostTurn(ctx, childSessionID, store.PromptSubmissionOriginWorkerCloseout, closeout); err == nil {
				messages, err := loadChildMessages(ctx, resolver, childSessionID)
				if err != nil {
					return WorkerSummaryOutcome{}, fmt.Errorf("load canceled worker transcript: %w", err)
				}
				if accepted, _, ok := workercompletion.AcceptedWorkerReport(messages, opts.WorkerJobID); ok {
					outcome := acceptedWorkerOutcome(accepted)
					outcome.Provenance = "cancel_complete_leg"
					return canceledWorkerOutcome(outcome, cancelReason), nil
				}
			}
		}
	}
	return WorkerSummaryOutcome{
		Status:     string(api.WorkerSummaryStatusFailed),
		Report:     workercompletion.WorkerCompletionReport{RemainingRisk: AppendRemainingRisk(nil, cancelReason)},
		Provenance: "stopped",
	}, nil
}

func canceledWorkerOutcome(outcome WorkerSummaryOutcome, reason string) WorkerSummaryOutcome {
	outcome.Status = string(api.WorkerSummaryStatusPartial)
	if outcome.Report.DeclaredLegStatus == "" {
		outcome.Report.DeclaredLegStatus = outcome.Report.LegStatus
	}
	if outcome.Report.LegStatus == "" || outcome.Report.LegStatus == workercompletion.LegStatusComplete {
		outcome.Report.LegStatus = workercompletion.LegStatusPartial
	}
	outcome.Report.RemainingRisk = AppendRemainingRisk(outcome.Report.RemainingRisk, reason)
	return outcome
}

func scopeWorkerFinalizeLedger(resolver WorkerSummaryResolver, opts WorkerSummaryFinalizeOpts) WorkerSummaryFinalizeOpts {
	if strings.TrimSpace(opts.WorkerJobID) == "" || opts.Ledger == nil {
		return opts
	}
	opts.Ledger = ledgerReaderForWorkerJob(opts.Ledger, resolver, opts.WorkerJobID)
	return opts
}

func AppendRemainingRisk(list []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return list
	}
	for _, existing := range list {
		if strings.TrimSpace(existing) == value {
			return list
		}
	}
	return append(list, value)
}

func acceptedWorkerOutcome(accepted *api.WorkerReportAcceptance) WorkerSummaryOutcome {
	report := workercompletion.ReportFromWire(accepted.Report)
	report.DeclaredLegStatus = report.LegStatus
	return WorkerSummaryOutcome{Status: StateFromLegStatus(report.LegStatus), Summary: report.Brief, Report: report, Grounding: accepted.Grounding, ReportEvaluated: true, Provenance: "complete_leg"}
}

func StateFromLegStatus(status string) string {
	switch strings.TrimSpace(strings.ToLower(status)) {
	case workercompletion.LegStatusComplete:
		return string(api.WorkerSummaryStatusComplete)
	case workercompletion.LegStatusPartial, workercompletion.LegStatusBlocked:
		return string(api.WorkerSummaryStatusPartial)
	default:
		return ""
	}
}

// JobChanges reads the recorded changes of one job.
func (o WorkerSummaryFinalizeOpts) JobChanges(ctx context.Context, jobID string) workercompletion.RecordedChanges {
	if o.RecordedChanges == nil {
		return workercompletion.RecordedChanges{}
	}
	return o.RecordedChanges(ctx, jobID)
}

// missingReportOutcome fails a round that ended without an accepted report and
// says why. Its work stays with the job; nothing reports on the worker's behalf.
func missingReportOutcome(ctx context.Context, childSessionID, agentType string, messages []api.Message, opts WorkerSummaryFinalizeOpts) (WorkerSummaryOutcome, error) {
	evaluated, err := workercompletion.EvaluateWorkerSummary(ctx, workercompletion.WorkerSummaryEvalInput{
		AgentType: agentType, MissingReport: !opts.SpendLimitReached, SpendLimitReached: opts.SpendLimitReached,
		ChildSessionID: childSessionID, ChildMessages: messages, ProjectDir: opts.ProjectDir, ProjectRoots: opts.ProjectRoots,
		ActiveRootID: opts.ActiveRootID, WorkspaceCheck: opts.WorkspaceCheck, Hints: opts.WorkflowHints, Ledger: opts.Ledger,
		Pipeline: opts.Pipeline, Reach: opts.Reach, RecordedChanges: opts.JobChanges(ctx, opts.WorkerJobID),
	})
	if err != nil {
		return WorkerSummaryOutcome{}, err
	}
	provenance := "report_missing"
	if opts.SpendLimitReached {
		provenance = "spend_limit"
	}
	return WorkerSummaryOutcome{
		Status:          string(api.WorkerSummaryStatusFailed),
		HintCode:        evaluated.HintCode.String(),
		PolicyFeedback:  evaluated.PolicyFeedback(),
		Grounding:       &evaluated.Grounding,
		ReportEvaluated: true,
		Provenance:      provenance,
	}, nil
}
