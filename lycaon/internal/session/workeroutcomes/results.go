package workeroutcomes

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/pkg/api"
)

type SummaryProjection interface {
	Append(context.Context, string, SummaryInput) (string, error)
	Tags(context.Context, string) ([]api.WorkerSummaryMeta, error)
}
type CancellationProjection interface {
	Append(context.Context, string, CancellationInput) error
}
type TerminalProofs interface {
	RecordWorkerTerminalProof(context.Context, string, string, string) error
}
type WorkerDecisions interface {
	GetByJob(context.Context, string) (api.WorkerDecisionRequest, bool, error)
}
type ActiveWorkflow interface {
	ScaffoldVarsForSession(context.Context, string) (map[string]any, error)
}
type SessionLimits interface {
	Effective(context.Context, *api.Session) (settings.SessionLimits, error)
}

type Results struct {
	tasks          FencedTasks
	summaries      SummaryProjection
	cancellations  CancellationProjection
	proofs         TerminalProofs
	decisions      WorkerDecisions
	workflowSource ActiveWorkflow
	digests        *Digests
	sessions       Sessions
	limits         SessionLimits
	closure        ProgressClosureReader
	workerNames    workercompletion.WorkerNames
	resultNotices  ResultNotices
	resultFacts    ResultFactsLookup
}

// ResultNotices describes a settled worker round for its coordinator's
// notice. The attempt identifies the job claim that produced it.
type ResultNotices func(ctx context.Context, jobID string) (notice *anchor.FinishedWorker, attempt int, err error)

type ResultPorts struct {
	Tasks          FencedTasks
	Summaries      SummaryProjection
	Cancellations  CancellationProjection
	Proofs         TerminalProofs
	Decisions      WorkerDecisions
	WorkflowSource ActiveWorkflow
	Digests        *Digests
	Sessions       Sessions
	Limits         SessionLimits
	Closure        ProgressClosureReader
}

func NewResults(ports ResultPorts) *Results {
	return &Results{tasks: ports.Tasks, summaries: ports.Summaries, cancellations: ports.Cancellations, proofs: ports.Proofs, decisions: ports.Decisions, workflowSource: ports.WorkflowSource, digests: ports.Digests, sessions: ports.Sessions, limits: ports.Limits, closure: ports.Closure}
}
func (m *Results) SetSummaries(summaries SummaryProjection) { m.summaries = summaries }
func (m *Results) SetWorkers(tasks FencedTasks)             { m.tasks = tasks }
func (m *Results) SetProofs(proofs TerminalProofs)          { m.proofs = proofs }
func (m *Results) SetDecisions(decisions WorkerDecisions)   { m.decisions = decisions }
func (m *Results) SetWorkflowSource(source ActiveWorkflow)  { m.workflowSource = source }
func (m *Results) SetClosure(closure ProgressClosureReader) { m.closure = closure }

// SetWorkerNames names the worker a job's round belongs to in its facts.
func (m *Results) SetWorkerNames(names workercompletion.WorkerNames) {
	m.workerNames = names
}

// SetResultNotices sets how a settled round is described to its coordinator.
func (m *Results) SetResultNotices(notices ResultNotices) { m.resultNotices = notices }

// SetResultFacts sets the lightweight live lookup of a round's disposition and
// acknowledgement state used by CompletionOwed.
func (m *Results) SetResultFacts(facts ResultFactsLookup) { m.resultFacts = facts }

// ValidateWorkflow rejects incomplete worker-to-workflow composition.
func (m *Results) ValidateWorkflow() error {
	if m == nil || m.proofs == nil || m.workflowSource == nil {
		return errors.New("worker outcomes require workflow proofs and run state")
	}
	return nil
}

// RecordTerminalProof records stored summary status.
func (m *Results) RecordTerminalProof(ctx context.Context, parentID, jobID, status string) error {
	if err := m.ValidateWorkflow(); err != nil {
		return err
	}
	if strings.TrimSpace(jobID) == "" {
		return nil
	}
	if summary := m.workerSummaryStatusForJob(ctx, parentID, jobID); summary != "" {
		status = summary
	}
	return m.proofs.RecordWorkerTerminalProof(ctx, parentID, jobID, status)
}

func (m *Results) workerSummaryStatusForJob(ctx context.Context, parentID, jobID string) string {
	if m == nil {
		return ""
	}
	tags, err := m.summaries.Tags(ctx, parentID)
	if err != nil {
		return ""
	}
	jobID = strings.TrimSpace(jobID)
	latest := ""
	for _, tag := range tags {
		if strings.TrimSpace(tag.WorkerID) != jobID {
			continue
		}
		st := strings.TrimSpace(string(tag.Status))
		if st == "" || st == string(api.WorkerSummaryStatusNeedsDecision) {
			continue
		}
		latest = st
	}
	return latest
}

// EnvelopeForTerminal builds terminal worker identity and digest references;
// result facts are read live at wake admission and kick delivery. With an error
// it returns what it could read.
func (m *Results) EnvelopeForTerminal(ctx context.Context, sessionID, completingJobID string) (anchor.Envelope, error) {
	var env anchor.Envelope
	if m == nil {
		return env, nil
	}
	jobID := strings.TrimSpace(completingJobID)
	if jobID == "" {
		// Manifest hooks may omit the completing job.
		jobID = m.workerCycleCompletingJobID(ctx, sessionID)
	}
	if jobID == "" {
		return env, nil
	}
	env.Subject = jobID
	task, err := m.readJob(ctx, jobID)
	if task != nil {
		env.CompletedAt = task.CompletedAt
	}
	if digest := m.digests.Digest(jobID); digest != "" {
		env.WorkerDigest = digest
	}
	if m.decisions != nil {
		req, ok, decisionErr := m.decisions.GetByJob(ctx, jobID)
		if decisionErr != nil {
			err = errors.Join(err, fmt.Errorf("read worker decision for %s: %w", jobID, decisionErr))
		} else if ok {
			env.WithWorkerDecision(req, m.workerName(ctx, jobID))
		}
	}
	return env, err
}

// workerCycleCompletingJobID returns completing_job_id from active-run worker_cycle scaffold vars.
func (m *Results) workerCycleCompletingJobID(ctx context.Context, sessionID string) string {
	if m == nil || m.workflowSource == nil {
		return ""
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	vars, err := m.workflowSource.ScaffoldVarsForSession(ctx, sessionID)
	if err != nil {
		return ""
	}
	wc, _ := vars["worker_cycle"].(map[string]any)
	if wc == nil {
		return ""
	}
	jobID, _ := wc["completing_job_id"].(string)
	return strings.TrimSpace(jobID)
}

// readJob returns the job, or nil when there is none by that ID.
func (m *Results) readJob(ctx context.Context, jobID string) (*api.WorkerTask, error) {
	if m == nil || m.tasks == nil {
		return nil, nil
	}
	task, _, err := m.tasks.ReadTask(ctx, jobID)
	if err != nil {
		return nil, fmt.Errorf("read worker job %s: %w", jobID, err)
	}
	return task, nil
}

// TaskByID returns a worker job snapshot for outcome bridging, propagating read errors.
func (m *Results) TaskByID(ctx context.Context, jobID string) (SummaryInput, bool, error) {
	task, err := m.readJob(ctx, jobID)
	if err != nil || task == nil {
		return SummaryInput{}, false, err
	}
	return summaryInputFromTask(task), true, nil
}

func summaryInputFromTask(task *api.WorkerTask) SummaryInput {
	out := SummaryInput{
		JobID:           task.ID,
		Attempt:         task.Attempt,
		AgentType:       task.AgentType,
		DelegationID:    task.DelegationID,
		LegID:           task.LegID,
		WorkerRecordID:  task.WorkerRecordID,
		Round:           task.Round,
		ResultHandle:    task.ResultHandle,
		ParentSessionID: task.ParentSessionID,
		ChildSessionID:  task.ChildSessionID,
		ProjectDir:      task.WorkspacePath,
		ProjectID:       task.ProjectID,
		CompletedAt:     task.CompletedAt,
	}
	if task.Result != nil {
		out.NextRound = task.Result.NextRound
		out.NextRefused = task.Result.NextRefused
		out.Provenance = task.Result.Provenance
		out.ChangeReport = task.Result.ChangeReport
	}
	if task.Status == api.WorkerStatusFailed && task.Result != nil && task.Result.CompletionReport != nil {
		out.Report = workercompletion.ReportFromWire(task.Result.CompletionReport)
		out.GroundingOut = task.Result.Grounding
	}
	return out
}

// ProjectResult projects a committed result to the parent transcript.
func (m *Results) ProjectResult(ctx context.Context, task SummaryInput, result api.WorkerResult) (string, error) {
	if result.Status == string(api.WorkerStatusCanceled) {
		report := api.WorkerChangeReport{}
		if result.ChangeReport != nil {
			report = *result.ChangeReport
		}
		err := m.cancellations.Append(ctx, task.ParentSessionID, CancellationInput{
			JobID: task.JobID, ChildSessionID: task.ChildSessionID, AgentType: task.AgentType,
			Report: report, Result: result, CompletionReport: workercompletion.ReportFromWire(result.CompletionReport),
		})
		return string(api.WorkerSummaryStatusCanceled), err
	}
	task.Summary = result.Summary
	task.Report = workercompletion.ReportFromWire(result.CompletionReport)
	task.Status = result.Status
	task.HintCode = result.HintCode
	task.PolicyFeedback = result.PolicyFeedback
	task.ReportEvaluated = result.ReportEvaluated
	if result.ChangeReport != nil {
		task.ChangeReport = result.ChangeReport
	}
	grounding := api.CitationGrounding{}
	if result.Grounding != nil {
		grounding = *result.Grounding
	}
	task.GroundingOut = &grounding
	return m.summaries.Append(ctx, task.ParentSessionID, task)
}

// ProjectFailure projects a terminal failure to the parent transcript.
func (m *Results) ProjectFailure(ctx context.Context, task SummaryInput, failure error) error {
	risk := ""
	if failure != nil {
		risk = strings.TrimSpace(failure.Error())
	}
	report := task.Report
	report.LegStatus = workercompletion.LegStatusBlocked
	if report.Brief == "" {
		report.Brief = "Worker coverage is incomplete."
	}
	if risk != "" {
		report.RemainingRisk = append(report.RemainingRisk, risk)
	}
	task.Report = report
	task.Status = string(api.WorkerSummaryStatusFailed)
	_, err := m.summaries.Append(ctx, task.ParentSessionID, task)
	return err
}

// RoundRunning reports whether a job's round is still running, which keeps
// its round notices actionable. A failed job read returns an error so callers
// keep the notice until the state can be read.
func (m *Results) RoundRunning(ctx context.Context, jobID string) (bool, error) {
	jobID = strings.TrimSpace(jobID)
	if m == nil || m.tasks == nil || jobID == "" {
		return true, nil
	}
	task, err := m.readJob(ctx, jobID)
	return task != nil && task.Status.IsExecuting(), err
}

func (m *Results) workerName(ctx context.Context, jobID string) string {
	if m.workerNames == nil {
		return ""
	}
	name, ok, err := m.workerNames(ctx, jobID)
	if err != nil {
		slog.WarnContext(ctx, "name worker for coordinator envelope", "job_id", jobID, "error", err)
	}
	if !ok {
		return ""
	}
	return name
}
