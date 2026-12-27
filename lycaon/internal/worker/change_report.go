package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/pkg/api"
)

// ChangeReportDeps loads host observations for worker reports.
type ChangeReportDeps struct {
	Messages   func(ctx context.Context, childSessionID string) ([]api.Message, error)
	SourceRuns func(ctx context.Context, childSessionID string) ([]workercompletion.WorkerInvocationReceipt, error)
}

// A concurrent stop may have already observed and released the workspace.
func copyCanceledResult(task *api.WorkerTask, result *api.WorkerResult) bool {
	if result == nil || task.Status != api.WorkerStatusCanceled || task.Result == nil || task.Result.ChangeReport == nil {
		return false
	}
	*result = *task.Result
	return true
}

func hostCancellationResult(ctx context.Context, task api.WorkerTask, deps ChangeReportDeps) api.WorkerResult {
	var result api.WorkerResult
	if copyCanceledResult(&task, &result) {
		return result
	}
	// A mutable folder is inspected under the settlement lock. Until that
	// happens only the receipts are known.
	var report api.WorkerChangeReport
	if needsRoundInspection(&task) {
		proof := workercompletion.BuildWorkerCompletionProof(deps.messages(ctx, task.ChildSessionID), workercompletion.SourceRevision{})
		report = api.WorkerChangeReport{
			MutationTools: proof.MutationTools, SurveyTools: proof.SurveyTools,
			ReceiptCount: proof.ReceiptCount, WorkspaceDirty: true,
		}
	} else {
		report = BuildChangeReport(ctx, task, deps)
	}
	return api.WorkerResult{Status: "canceled", Response: "canceled", ChangeReport: &report}
}

// Recovered and self-canceled jobs retain the same host observations as explicit stops.
func cancellationResultForJob(ctx context.Context, tasks WorkerTasks, jobID string, deps ChangeReportDeps) (*api.WorkerResult, error) {
	task, ok, err := tasks.ReadTask(ctx, jobID)
	if err != nil || !ok || task.Status.IsTerminal() {
		return nil, err
	}
	result := hostCancellationResult(ctx, *task, deps)
	return &result, nil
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
	revision, rootDigest := invocation.SourceRevisionForRoot(task.WorkspaceRoot)
	entries, inspectErr := session.InspectOverlayChangedEntries(ctx, &task, nil, "")
	proof, summaryErr := workercompletion.BuildWorkerCompletionProofWithEntries(
		childMessages,
		entries,
		taskSuggestedPaths(&task),
		workercompletion.SourceRevision{Revision: revision, RootDigest: rootDigest},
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
		MutationTools:  append([]string(nil), proof.MutationTools...),
		SurveyTools:    append([]string(nil), proof.SurveyTools...),
		ReceiptCount:   proof.ReceiptCount,
	}
}

// SourceEvidenceContext supplies source identity for advisory validation evidence.
type SourceEvidenceContext struct {
	// Workspaces owns the observation trackers that invalidate receipts made stale by source changes.
	// Without it no receipt can be proved current, so evidence is unmet.
	Workspaces      *workerworkspace.Service
	DeclaredCommand func(context.Context, *api.WorkerTask) string
	SourceRevision  func(context.Context, *api.WorkerTask) workercompletion.SourceRevision
}

func (g SourceEvidenceContext) command(ctx context.Context, task *api.WorkerTask) string {
	if g.DeclaredCommand == nil {
		return ""
	}
	return g.DeclaredCommand(ctx, task)
}

func (g SourceEvidenceContext) revision(ctx context.Context, task *api.WorkerTask) workercompletion.SourceRevision {
	if g.SourceRevision == nil {
		return workercompletion.SourceRevision{}
	}
	return g.SourceRevision(ctx, task)
}

// CancelToolDeps wires the coordinator worker_cancel tool.
type CancelToolDeps struct {
	Cancel *CancelService
	// Workers resolves the worker a call names and what stopping it means.
	Workers *workerops.Service
}

// RegisterWorkerCancelTool registers worker_cancel(worker, reason?) for coordinator sessions.
func RegisterWorkerCancelTool(reg *tools.DefaultRegistry, deps CancelToolDeps) error {
	if reg == nil || deps.Cancel == nil {
		return fmt.Errorf("registry and cancel service required")
	}
	return reg.Register("worker_cancel", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		name := strings.TrimSpace(stringArg(args["worker"]))
		if name == "" {
			return "", fmt.Errorf("worker is required")
		}
		reason, _ := args["reason"].(string)
		if deps.Workers == nil {
			return "", fmt.Errorf("worker operations not configured")
		}
		op, err := toolOp("worker_cancel", tctx)
		if err != nil {
			return "", err
		}
		result := map[string]any{}
		outcome := api.ActionResultOutcomeCanceled
		cancel := func(ctx context.Context, jobID string) error {
			captureWorkerSubject(tctx, deps.Cancel.Tasks, jobID)
			out, err := deps.Cancel.CancelForSession(ctx, tctx.Identity.SessionID, jobID, reason)
			if err != nil {
				return err
			}
			if !out.Status.IsTerminal() {
				outcome = api.ActionResultOutcomeCancellationRequested
			}
			// Settlement hashes belong to the host's verification record.
			out.Report.SourceRevision, out.Report.SourceRootDigest = "", ""
			if out.Result.ChangeReport != nil {
				out.Result.ChangeReport = &out.Report
			}
			result["status"], result["change_report"], result["result"] = out.Status, out.Report, out.Result
			return nil
		}
		stop, err := deps.Workers.Stop(ctx, coordinatorActor(tctx), op, name, reason, cancel)
		if err != nil {
			return "", workerToolReject("worker_cancel", name, "", err)
		}
		if tctx.Effects.Out != nil {
			tctx.Effects.Out.StateCardFact(api.ActionFact{Kind: api.ActionFactResult, Outcome: outcome})
		}
		result["worker"] = stop.Worker
		if stop.Withdrawn {
			result["withdrawn"] = true
		}
		raw, err := json.Marshal(result)
		if err != nil {
			return "", err
		}
		return string(raw), nil
	})
}

// RegisterAnswerDecisionTool registers worker decision answers.
func RegisterAnswerDecisionTool(reg *tools.DefaultRegistry, deps AnswerDecisionToolDeps) error {
	if reg == nil || deps.Answer == nil {
		return fmt.Errorf("registry and answer decision service required")
	}
	svc := deps.Answer
	return reg.Register("answer_decision", func(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
		name := strings.TrimSpace(stringArg(args["worker"]))
		answer := strings.TrimSpace(stringArg(args["answer"]))
		resolvedBy := strings.TrimSpace(stringArg(args["resolved_by"]))
		if name == "" || answer == "" {
			return "", fmt.Errorf("worker and answer are required")
		}
		if deps.Workers == nil {
			return "", fmt.Errorf("worker operations not configured")
		}
		jobID, unlock, err := deps.Workers.Asking(ctx, coordinatorActor(tctx), name)
		if err != nil {
			return "", workerToolReject("answer_decision", name, "", err)
		}
		defer unlock()
		captureWorkerSubject(tctx, svc.Tasks, jobID)
		out, err := svc.AnswerJob(ctx, strings.TrimSpace(tctx.Identity.SessionID), name, jobID, answer, resolvedBy)
		if err != nil {
			return "", err
		}
		if tctx.Effects.Out != nil {
			subject := tctx.Effects.Out.DisplaySubject
			if subject != "" {
				subject += " · "
			}
			tctx.SetDisplaySubject(subject + out.Option)
		}
		raw, _ := json.Marshal(map[string]any{
			"status":      "resumed",
			"worker":      name,
			"answer":      out.Option,
			"resolved_by": out.ResolvedBy,
		})
		return string(raw), nil
	})
}

// AnswerDecisionToolDeps wires the coordinator answer_decision tool.
type AnswerDecisionToolDeps struct {
	Answer *AnswerDecisionService
	// Workers resolves the worker a call names to its asking round.
	Workers *workerops.Service
}
