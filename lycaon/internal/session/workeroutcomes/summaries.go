package workeroutcomes

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workerresults"
	"github.com/lycaon/lycaon/internal/sourceref"
	"github.com/lycaon/lycaon/pkg/api"
)

type workerSummaryDraft struct {
	input         SummaryInput
	parent        *api.Session
	task          *api.WorkerTask
	childMessages []api.Message
	report        workercompletion.WorkerCompletionReport
	proof         workercompletion.WorkerCompletionProof
	summary       string
	hintCode      string
	status        string
	body          string
	maxChars      int
	// notice is the host's account of a check the report failed.
	notice   string
	rejected *workercompletion.RejectedReferences
}

// Append adds a terminal worker row to the parent transcript.
func (m *Summaries) Append(ctx context.Context, parentID string, in SummaryInput) (string, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.evidenceStore == nil) {
		return "", fmt.Errorf("worker summary service unavailable")
	}
	in.JobID = strings.TrimSpace(in.JobID)
	in.ChildSessionID = strings.TrimSpace(in.ChildSessionID)
	in.AgentType = strings.TrimSpace(in.AgentType)
	if in.JobID == "" || in.AgentType == "" {
		return "", fmt.Errorf("worker summary identity required")
	}
	var childMessages []api.Message
	if in.ChildSessionID != "" {
		var err error
		childMessages, err = m.transcriptStore.GetWorkerJobMessages(ctx, in.ChildSessionID, in.JobID)
		if err != nil {
			return "", fmt.Errorf("load worker summary transcript: %w", err)
		}
	}
	var task *api.WorkerTask
	if strings.TrimSpace(in.JobID) != "" && m.tasks != nil {
		loaded, ok, err := m.tasks.ReadTask(ctx, in.JobID)
		if err != nil {
			return "", fmt.Errorf("read worker job %s for its summary: %w", in.JobID, err)
		}
		if ok {
			task = loaded
		}
	}
	report := in.Report
	report.Normalize()
	summary := strings.TrimSpace(report.Brief)
	if summary == "" {
		summary = strings.TrimSpace(in.Summary)
	}
	hintCode := strings.TrimSpace(in.HintCode)
	status, err := declaredSummaryStatus(in.Status, report.LegStatus)
	if err != nil {
		return "", err
	}
	parent, err := m.sessionStore.Get(ctx, parentID)
	if err != nil {
		return "", fmt.Errorf("load worker summary parent: %w", err)
	}
	// The check of the report and the card it is shown on keep to one limit.
	maxChars, err := m.limits.WorkerSummaryMaxChars(ctx, parent)
	if err != nil {
		return "", err
	}
	var proof workercompletion.WorkerCompletionProof
	var changes workercompletion.WorkspaceChangeObservation
	if status == string(api.WorkerSummaryStatusNeedsDecision) {
		proof, changes = m.LiveProof(ctx, task, childMessages, in.ProjectDir)
	} else {
		proof, changes = m.committedProof(ctx, task, childMessages, in.ProjectDir, in.ChangeReport)
	}
	feedback := in.PolicyFeedback
	if feedback != nil && feedback.Code != hintCode {
		return "", fmt.Errorf("worker policy feedback code does not match hint_code")
	}
	if !in.ReportEvaluated && feedback == nil && status != string(api.WorkerSummaryStatusFailed) {
		if report.Brief == "" {
			report.Brief = summary
		}
		eval, err := workercompletion.EvaluateWorkerSummary(ctx, workercompletion.WorkerSummaryEvalInput{MaxChars: maxChars, AgentType: in.AgentType, Report: report, MissingReport: summary == "" && report.LegStatus == "", ChildSessionID: in.ChildSessionID, ChildMessages: childMessages, ProjectDir: in.ProjectDir, ProjectRoots: in.ProjectRoots, ActiveRootID: in.ActiveRootID, WorkspaceCheck: m.workspaceCheck, WorkspaceChanges: &changes, Hints: m.workflowHints, Ledger: workercloseout.LedgerForMessages(m.evidenceStore, childMessages), SessionLedger: m.evidenceStore, Pipeline: m.oarPipeline})
		if err != nil {
			return "", err
		}
		if in.GroundingOut != nil {
			*in.GroundingOut = eval.Grounding
		}
		if eval.Status == string(api.WorkerSummaryStatusPartial) {
			status = string(api.WorkerSummaryStatusPartial)
		}
		if hintCode == "" {
			hintCode = eval.HintCode.String()
			feedback = eval.PolicyFeedback()
		}
		summary = eval.Summary
	}
	notice := ""
	var check reportCheck
	if feedback != nil || summary == "" && hintCode != "" {
		check = reportCheckFor(ctx, m.workflowHints, hintCode, feedback)
		notice, err = check.notice(ctx, strings.TrimSpace(report.Brief) != "")
		if err != nil {
			return "", err
		}
	}
	return m.completeWorkerSummary(ctx, parentID, workerSummaryDraft{
		input: in, parent: parent, task: task, childMessages: childMessages, report: report, proof: proof,
		summary: summary, hintCode: hintCode, status: status, maxChars: maxChars, notice: notice, rejected: check.rejected,
	})
}

// declaredSummaryStatus reads the settlement status from the declared status,
// else from the report's leg status. Summary text never decides it.
func declaredSummaryStatus(declared, legStatus string) (string, error) {
	if declared != "" {
		if _, ok := api.ParseWorkerSummaryStatus(declared); !ok {
			return "", fmt.Errorf("worker summary status %q is not a settlement status", declared)
		}
		return declared, nil
	}
	if status := workercloseout.StateFromLegStatus(legStatus); status != "" {
		return status, nil
	}
	return "", fmt.Errorf("worker summary declares no status")
}

func (m *Summaries) completeWorkerSummary(
	ctx context.Context,
	parentID string,
	draft workerSummaryDraft,
) (string, error) {
	// Decision cards require a committed suspension.
	var decisionReq *api.WorkerDecisionRequest
	completionStatus := draft.input.Status
	if draft.task != nil && draft.task.Result != nil {
		completionStatus = draft.task.Result.Status
	}
	if m.decisions != nil {
		dec, ok, err := m.decisions.GetByJob(ctx, draft.input.JobID)
		if err != nil {
			return "", fmt.Errorf("load worker decision: %w", err)
		}
		if ok {
			completionStatus = string(api.WorkerSummaryStatusNeedsDecision)
			req := dec
			decisionReq = &req
		}
	}
	if completionStatus == string(api.WorkerSummaryStatusNeedsDecision) {
		if decisionReq == nil && m.decisions == nil {
			return "", fmt.Errorf("suspended worker decision store unavailable")
		}
		if decisionReq == nil {
			return "", fmt.Errorf("suspended worker decision missing")
		}
		draft.status = string(api.WorkerSummaryStatusNeedsDecision)
		draft.hintCode, draft.notice, draft.rejected = "", "", nil
		var err error
		if draft.summary, draft.body, err = FormatWorkerDecision(ctx, draft.input.AgentType, *decisionReq); err != nil {
			return "", err
		}
	}
	proof := draft.proof
	// The round's programs end before its record is written, which names what is left.
	ending := bgprocess.WithTerminationReason(ctx, bgprocess.TerminationWorkerCompleted)
	// A repeated delivery has nothing to stop any more, so the folder's record is asked too.
	stopErr := m.resources.StopPrograms(ending, draft.input.ChildSessionID)
	if stopErr == nil && draft.task != nil && m.programsLeft != nil && m.programsLeft(draft.task) {
		stopErr = exec.ErrStopIncomplete
	}
	if stopErr != nil {
		risk, err := m.programsLeftRisk(stopErr)
		if err != nil {
			return "", err
		}
		draft.report.RemainingRisk = append(slices.Clone(draft.report.RemainingRisk), risk)
	}
	draft.report = workercompletion.EnrichWorkerCompletionReport(draft.report, proof, draft.status)
	if decisionReq == nil {
		draft.status = string(m.overlayStatus(
			ctx, api.WorkerSummaryStatus(draft.status), draft.task,
		))
	}
	worker := m.names.Name(ctx, draft.input.JobID)
	nextRound := draft.input.NextRound
	nextRefused := draft.input.NextRefused
	if draft.task != nil && draft.task.Result != nil {
		if nextRound == 0 && draft.task.Result.NextRound > 0 {
			nextRound = draft.task.Result.NextRound
		}
		if nextRefused == "" && draft.task.Result.NextRefused != "" {
			nextRefused = draft.task.Result.NextRefused
		}
	}
	env := workercompletion.WorkerCompletionEnvelope{
		Worker:          worker,
		JobID:           draft.input.JobID,
		ChildSessionID:  draft.input.ChildSessionID,
		AgentType:       draft.input.AgentType,
		State:           draft.status,
		HintCode:        draft.hintCode,
		NextRound:       nextRound,
		NextRefused:     string(nextRefused),
		PolicyNotice:    draft.notice,
		Summary:         draft.summary,
		Body:            draft.body,
		Rejected:        draft.rejected,
		Proof:           proof,
		Report:          draft.report,
		DecisionRequest: decisionReq,
	}
	if draft.task != nil {
		if ms := strings.TrimSpace(string(draft.task.MergeStatus)); ms != "" {
			env.MergeStatus = ms
		} else if m.overlayPending(ctx, draft.task) {
			env.MergeStatus = string(api.WorkerMergeStatusPending)
		}
	}
	delivery, err := m.delivery.Evaluate(ctx, env)
	if err != nil {
		return "", err
	}
	env = delivery.Envelope
	draft.status = env.State
	if delivery.Blocked {
		draft.input.GroundingOut = nil
		draft.childMessages = nil
	}
	envelope := workercompletion.FormatWorkerCompletionEnvelope(env)
	if strings.TrimSpace(draft.input.JobID) != "" {
		if summary := env.Proof.EffectiveChangedSummary(); summary != nil {
			m.changed.Put(draft.input.JobID, *summary)
		}
	}
	var childAreas projectroot.SessionAreas
	var areasForSession func(string) projectroot.SessionAreas
	if m.scratch != nil {
		areasForSession = projectroot.MemoizeSessionAreas(func(id string) projectroot.SessionAreas {
			areas, _ := m.scratch.SessionAreasFor(ctx, id)
			return areas
		})
		childAreas = areasForSession(draft.input.ChildSessionID)
	}
	ws := &api.WorkerSummaryMeta{
		SourceContext:  sourceref.ForResponseWithAreas(draft.childMessages, envelope, childAreas, areasForSession),
		DelegationID:   draft.input.DelegationID,
		LegID:          draft.input.LegID,
		WorkerRecordID: draft.input.WorkerRecordID,
		Round:          draft.input.Round,
		NextRound:      nextRound,
		NextRefused:    nextRefused,
		ResultHandle:   draft.input.ResultHandle,
		WorkerID:       draft.input.JobID,
		ChildSessionID: draft.input.ChildSessionID,
		AgentType:      draft.input.AgentType,
		Status:         api.WorkerSummaryStatus(draft.status),
		Grounding:      workercompletion.CitationGroundingWire(draft.input.GroundingOut),
		Envelope:       envelope,
	}
	occurrenceID := ""
	if ws.Status == api.WorkerSummaryStatusNeedsDecision {
		if draft.input.Attempt <= 0 {
			return "", fmt.Errorf("needs_decision worker summary requires originating attempt > 0")
		}
		occurrenceID = fmt.Sprintf("decision:attempt:%d", draft.input.Attempt)
	}
	dataDir := ""
	if m.dataDir != nil {
		dataDir = m.dataDir()
	}
	budget := workerresults.WithReportBudget(draft.maxChars, project.HostDataDir(dataDir, draft.parent.ProjectID))
	if err := m.cards.ProjectOccurrence(ctx, parentID, draft.input.JobID, occurrenceID, ws, budget); err != nil {
		return "", err
	}
	if err := MergeWorkerUntrustedIntoParent(ctx, m.sessionStore, m.transcriptStore, m.evidenceStore, parentID, draft.input.ChildSessionID); err != nil {
		return "", fmt.Errorf("merge worker untrusted-content state: %w", err)
	}
	if err := MergeWorkerSecretExposureIntoParent(ctx, m.sessionStore, m.transcriptStore, m.evidenceStore, parentID, draft.input.ChildSessionID); err != nil {
		return "", fmt.Errorf("merge worker secret-exposure state: %w", err)
	}
	// Completed child transcripts remain durable; turn state and background
	// processes reset at each round boundary while leaving the child scope open.
	// The worker's record already names a program that could not be stopped.
	if err := m.resources.ResetRuntime(ending, draft.input.ChildSessionID); err != nil && !exec.OnlyProgramsLeft(err) {
		return "", fmt.Errorf("reset worker runtime: %w", err)
	}
	// Worker events refresh the parent without a session-status edge.
	if m.grounding != nil && draft.input.DelegationID != "" {
		m.grounding.Reset(parentID)
	}
	return draft.status, nil
}

// programsLeftRisk is what the worker's record says about an incomplete stop. An
// error that is no such stop is returned.
func (m *Summaries) programsLeftRisk(stopErr error) (string, error) {
	if !errors.Is(stopErr, exec.ErrStopIncomplete) {
		return "", fmt.Errorf("stop the worker's programs: %w", stopErr)
	}
	code := policycode.WorkerProgramsLeftRunning.String()
	if m.workflowHints == nil {
		return "", fmt.Errorf("copy for %s unavailable: %w", code, stopErr)
	}
	return guidance.NormalizeRejectCodeView(code, m.workflowHints.HintCodes[code]).What, nil
}

// Tags returns tagged worker summaries without prose for grounding.
func (m *Summaries) Tags(ctx context.Context, sessionID string) ([]api.WorkerSummaryMeta, error) {
	msgs, err := m.transcriptStore.GetMessages(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	var tags []api.WorkerSummaryMeta
	for _, msg := range msgs {
		if msg.WorkerSummary == nil {
			continue
		}
		tag := *msg.WorkerSummary
		tag.DelegationID = strings.TrimSpace(tag.DelegationID)
		tag.LegID = strings.TrimSpace(tag.LegID)
		tag.ChildSessionID = strings.TrimSpace(tag.ChildSessionID)
		tags = append(tags, tag)
	}
	return tags, nil
}
