package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/pkg/api"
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
		ID:                    task.ID,
		ProjectID:             task.ProjectID,
		ParentSessionID:       task.ParentSessionID,
		ChildSessionID:        task.ChildSessionID,
		AgentType:             task.AgentType,
		WorkflowRunID:         task.WorkflowRunID,
		WorkflowPhase:         task.WorkflowPhase,
		WorkflowWorkID:        task.WorkflowWorkID,
		WorkerRecordID:        task.WorkerRecordID,
		ExecutionTarget:       task.ExecutionTarget,
		Status:                task.Status,
		ClaimedBy:             task.ClaimedBy,
		ClaimToken:            task.ClaimToken,
		Attempt:               task.Attempt,
		WorkspacePath:         task.WorkspacePath,
		WorkspaceRootID:       task.WorkspaceRootID,
		WorkspaceRoot:         task.WorkspaceRoot,
		WorkspaceBaselinePath: task.WorkspaceBaselinePath,
		WorkspaceOverlayPath:  task.WorkspaceOverlayPath,
		OverlayID:             task.OverlayID,
		Files:                 task.Files,
		Result:                task.Result,
		Error:                 task.Error,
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
		proof := workercompletion.BuildWorkerCompletionProof(deps.messages(ctx, task.ChildSessionID), workercompletion.SourceRevision{})
		report = api.WorkerChangeReport{
			MutationTools: proof.MutationTools, SurveyTools: proof.SurveyTools,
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

// reportedPaths are the paths a worker was given, which its change summary groups by.
func reportedPaths(task *api.WorkerTask) []string {
	if paths := task.EffectiveScope().Paths; len(paths) > 0 {
		return paths
	}
	return task.Files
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
	proof, summaryErr := workercompletion.BuildWorkerCompletionProofWithEntries(
		childMessages,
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
		MutationTools:  append([]string(nil), proof.MutationTools...),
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
}

func (g SourceEvidenceContext) command(ctx context.Context, task *api.WorkerTask) string {
	if g.DeclaredCommand == nil {
		return ""
	}
	return g.DeclaredCommand(ctx, task)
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
			result["status"] = out.Status
			result["change_report"] = workerresults.PublicReport(out.Report)
			result["result"] = workerresults.PublicResult(&out.Result)
			return nil
		}
		stop, err := deps.Workers.Stop(ctx, coordinatorActor(tctx), op, name, reason, cancel)
		if err != nil {
			return "", ToolRejectFromError("worker_cancel", name, "", err)
		}
		if stop.Status != "" {
			result["status"] = stop.Status
			if stop.Result != nil {
				result["result"] = stop.Result
			}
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
			return "", ToolRejectFromError("answer_decision", name, "", err)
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
