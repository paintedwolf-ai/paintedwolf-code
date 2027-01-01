package workerresults

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/pkg/api"
)

type MessageReader interface {
	GetMessages(context.Context, string) ([]api.Message, error)
}
type TranscriptWriter interface {
	Append(context.Context, string, ...api.Message) error
}
type TaskLookup interface {
	ReadTask(context.Context, string) (*api.WorkerTask, bool, error)
}
type CloseoutRecovery interface {
	ResumeWork(context.Context, string)
}

type Cards struct {
	closeouts  CloseoutRecovery
	messages   MessageReader
	transcript TranscriptWriter
	tasks      TaskLookup
	names      workercompletion.WorkerNames
}

// SetWorkerNames names the worker a held job's round belongs to.
func (m *Cards) SetWorkerNames(names workercompletion.WorkerNames) { m.names = names }

func NewCards(messages MessageReader, transcript TranscriptWriter, tasks TaskLookup, closeouts CloseoutRecovery) *Cards {
	return &Cards{messages: messages, transcript: transcript, tasks: tasks, closeouts: closeouts}
}
func (m *Cards) SetTasks(tasks TaskLookup) { m.tasks = tasks }

// HostTaskCallPrefix marks host-created worker cards.
const HostTaskCallPrefix = "task:"

// WorkerDispatchRowInput is the enqueue identity for a parent-chat worker card.
type WorkerDispatchRowInput struct {
	Label          string
	JobID          string
	AgentType      string
	Brief          string
	ChildSessionID string
	ToolCallID     string
}

type workerDispatchPair struct {
	Assistant api.Message
	Tool      api.Message
}

// Ensure records a missing transcript projection for a worker job.
func (m *Cards) Ensure(ctx context.Context, parentID string, in WorkerDispatchRowInput) error {
	if m == nil || m.messages == nil {
		return nil
	}
	parentID = strings.TrimSpace(parentID)
	jobID := strings.TrimSpace(in.JobID)
	if parentID == "" || jobID == "" {
		return nil
	}
	msgs, err := m.messages.GetMessages(ctx, parentID)
	if err != nil {
		return err
	}
	if _, ok := EnqueuedTaskToolMessageForJob(msgs, jobID); ok {
		return nil
	}
	pair, err := workerDispatchPairFrom(in)
	if err != nil {
		return err
	}
	if assistantID, call, ok := owningAssistantToolCall(msgs, in.ToolCallID); ok {
		toolMsg := pair.Tool
		if toolMsg.ToolResult != nil {
			tr := *toolMsg.ToolResult
			tr.AssistantMessageID = assistantID
			if name := strings.TrimSpace(call.Name); name != "" && guidance.StartsWorkerRound(name) {
				tr.Tool = name
			}
			if len(call.Args) > 0 {
				tr.ToolArgs = call.Args
			}
			toolMsg.ToolResult = &tr
		}
		return m.transcript.Append(ctx, parentID, toolMsg)
	}
	return m.transcript.Append(ctx, parentID, pair.Assistant, pair.Tool)
}

func workerDispatchPairFrom(in WorkerDispatchRowInput) (workerDispatchPair, error) {
	jobID := strings.TrimSpace(in.JobID)
	assistantID := uuid.NewString()
	toolCallID := strings.TrimSpace(in.ToolCallID)
	if toolCallID == "" {
		toolCallID = HostTaskCallPrefix + jobID
	}
	agentType := strings.TrimSpace(in.AgentType)
	brief := strings.TrimSpace(in.Brief)
	toolArgs := map[string]any{"job_id": jobID}
	if agentType != "" {
		toolArgs["agent_type"] = agentType
	}
	if brief != "" {
		toolArgs["brief"] = map[string]any{
			"goal":      brief,
			"done_when": []string{"Return the completed assignment."},
		}
	}
	payload := map[string]any{
		"job_id": jobID,
		"status": "enqueued",
	}
	if agentType != "" {
		payload["agent_type"] = agentType
	}
	if child := strings.TrimSpace(in.ChildSessionID); child != "" {
		payload["child_session_id"] = child
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return workerDispatchPair{}, fmt.Errorf("encode worker dispatch: %w", err)
	}
	content := string(raw)
	tr := guidance.ComposeToolResult(content, guidance.ToolResultFacts{
		Outcome: api.ToolResultOutcomeCompleted,
	})
	if tr == nil {
		tr = &api.ToolResult{Content: content}
	}
	guidance.ApplyTaskDispatchMetadata("task", tr, &api.WorkerDispatch{
		WorkerID: jobID, ChildSessionID: in.ChildSessionID, AgentType: agentType, Label: in.Label,
	})
	tr.Tool = "task"
	tr.ToolCallID = toolCallID
	tr.AssistantMessageID = assistantID
	tr.ToolArgs = toolArgs
	return workerDispatchPair{
		Assistant: api.Message{
			ID:        assistantID,
			Role:      api.MessageRoleAssistant,
			Origin:    api.MessageOriginHost,
			Authority: api.ContentAuthorityNone,
			TrustTier: api.ContentTrustTierTrusted,
			Content:   "",
			ToolCalls: []api.ToolCall{{
				Name: "task",
				ID:   toolCallID,
				Args: toolArgs,
			}},
		},
		Tool: api.Message{
			ID:         uuid.NewString(),
			Role:       api.MessageRoleTool,
			Origin:     api.MessageOriginTool,
			Authority:  api.ContentAuthorityNone,
			TrustTier:  api.ContentTrustTierUntrusted,
			Content:    content,
			ToolResult: tr,
		},
	}, nil
}

// Project appends a committed terminal worker result to the transcript without
// mutating the persisted dispatch row or its tool-call pairing.
func (m *Cards) Project(ctx context.Context, parentID, jobID string, ws *api.WorkerSummaryMeta) error {
	return m.ProjectOccurrence(ctx, parentID, jobID, "", ws)
}

type projectOptions struct {
	maxChars    int
	hostDataDir string
}

// ProjectOption configures how a worker outcome is projected to the parent chat.
type ProjectOption func(*projectOptions)

// WithReportBudget bounds oversized worker reports to maxChars runes, spilling
// the full report into hostDataDir so the coordinator can read the rest.
func WithReportBudget(maxChars int, hostDataDir string) ProjectOption {
	return func(o *projectOptions) {
		o.maxChars = maxChars
		o.hostDataDir = strings.TrimSpace(hostDataDir)
	}
}

// ProjectOccurrence appends a worker outcome keyed by a producer-supplied
// durable occurrenceID (or "terminal" when empty) without mutating the
// persisted dispatch row.
func (m *Cards) ProjectOccurrence(ctx context.Context, parentID, jobID, occurrenceID string, ws *api.WorkerSummaryMeta, opts ...ProjectOption) error {
	if m == nil || m.messages == nil {
		return fmt.Errorf("worker card service unavailable")
	}
	if ws == nil {
		return fmt.Errorf("worker summary required")
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return fmt.Errorf("worker summary job_id required")
	}
	if err := validateWorkerSummary(jobID, ws); err != nil {
		return err
	}
	if !ws.Status.IsJobFinal() && strings.TrimSpace(occurrenceID) == "" {
		return fmt.Errorf("nonterminal worker summary (%s) requires producer occurrence_id", ws.Status)
	}
	var task *api.WorkerTask
	if m.tasks != nil {
		found, ok, err := m.tasks.ReadTask(ctx, jobID)
		if err != nil {
			if ws.Status == api.WorkerSummaryStatusCanceled && db.IsDamaged(err) {
				ok = found != nil
			} else {
				return fmt.Errorf("read worker job %s for its card: %w", jobID, err)
			}
		}
		if ok {
			task = found
			populateSummaryRoundWire(ws, task)
		}
	}
	msgs, err := m.messages.GetMessages(ctx, parentID)
	if err != nil {
		return err
	}
	if _, ok := EnqueuedTaskToolMessageForJob(msgs, jobID); !ok {
		in := WorkerDispatchRowInput{JobID: jobID, AgentType: ws.AgentType, Label: workeridentity.DisplayLabel(ws.WorkerName, ws.AgentType, "")}
		if task != nil {
			in.Label = task.Label
			in.AgentType = task.AgentType
			in.Brief = task.Brief
			in.ChildSessionID = task.ChildSessionID
			// Terminal delivery retries until the original tool response is persisted.
			in.ToolCallID = task.SourceCall.ID
		}
		if err := m.Ensure(ctx, parentID, in); err != nil {
			return err
		}
		msgs, err = m.messages.GetMessages(ctx, parentID)
		if err != nil {
			return err
		}
	}
	if _, ok := EnqueuedTaskToolMessageForJob(msgs, jobID); !ok {
		return fmt.Errorf("worker card projection missing for job %s", jobID)
	}
	// A terminal observation invalidates earlier conclusions even if publication fails.
	if m.closeouts != nil {
		m.closeouts.ResumeWork(ctx, parentID)
	}
	var cfg projectOptions
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	message, err := workerCompletionMessage(ctx, parentID, jobID, occurrenceID, ws, cfg)
	if err != nil {
		return err
	}
	if err := m.transcript.Append(ctx, parentID, message); err != nil {
		if errors.Is(err, store.ErrDuplicateMessageID) {
			return nil
		}
		return err
	}
	return nil
}

const workerCompletionMessageNamespace = "worker.completion.summary"

// WorkerCompletionMessageID derives the deterministic message ID for one
// worker outcome: (parentID, jobID, "terminal") when occurrenceID is empty,
// or (parentID, jobID, occurrenceID) for a producer-supplied nonterminal
// occurrence.
func WorkerCompletionMessageID(parentID, jobID, occurrenceID string) string {
	occ := strings.TrimSpace(occurrenceID)
	if occ == "" {
		occ = "terminal"
	}
	key := workerCompletionMessageNamespace + ":" +
		strings.TrimSpace(parentID) + ":" +
		strings.TrimSpace(jobID) + ":" + occ
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
}

func workerCompletionMessage(ctx context.Context, parentID, jobID, occurrenceID string, ws *api.WorkerSummaryMeta, cfg projectOptions) (api.Message, error) {
	envelope := strings.TrimSpace(ws.Envelope)
	var parts []api.MessageContentPart
	if env, ok := workercompletion.ParseWorkerCompletionEnvelope(envelope); ok {
		var spill workercompletion.ReportSpill
		if cfg.maxChars > 0 {
			body := workercompletion.FormatWorkerReportBody(env)
			totalRunes := utf8.RuneCountInString(body)
			if totalRunes > cfg.maxChars {
				if out := tooloutput.SpillWholeRaw(ctx, cfg.hostDataDir, tooloutput.Screened(body), 0); out.SpillPath != "" && !out.SpillCapped && out.RejectCode.IsZero() {
					spill = workercompletion.ReportSpill{
						Path:       out.SpillPath,
						TotalRunes: totalRunes,
						TotalLines: textfile.CountLines(body),
						MaxChars:   cfg.maxChars,
					}
				} else {
					notice, err := reportNotKept(ctx, out, totalRunes, cfg.maxChars)
					if err != nil {
						return api.Message{}, err
					}
					spill.NotKept = notice
				}
			}
		}
		parts = workercompletion.FormatWorkerModelParts(env, spill, time.Now().UTC())
	}
	return api.Message{
		ID:            WorkerCompletionMessageID(parentID, jobID, occurrenceID),
		Role:          api.MessageRoleUser,
		Origin:        api.MessageOriginHost,
		Authority:     api.ContentAuthorityNone,
		TrustTier:     api.ContentTrustTierUntrusted,
		Visibility:    api.MessageVisibilityInternal,
		WorkerID:      strings.TrimSpace(jobID),
		Content:       envelope,
		ContentParts:  parts,
		WorkerSummary: ws,
		SourceContext: ws.SourceContext,
		// Preserve completion structure during context compaction.
		Diet: &api.MessageDiet{Stamp: compaction.DietStampPreserveStructure, Source: api.MessageDietSourceWorkerEnvelope},
	}, nil
}

// ReportRecorded reports whether the worker records hold the text of a job's report.
func (m *Cards) ReportRecorded(ctx context.Context, jobID string) (bool, error) {
	if m.tasks == nil {
		return false, nil
	}
	task, ok, err := m.tasks.ReadTask(ctx, jobID)
	if err != nil {
		return false, fmt.Errorf("read the report of worker job %s: %w", jobID, err)
	}
	return ok && task.Result != nil && task.Result.CompletionReport != nil && task.Result.CompletionReport.Brief != "", nil
}

// reportNotKept says why no file holds a report that is over the budget.
func reportNotKept(ctx context.Context, out tooloutput.WireSpillOutcome, chars, maxChars int) (string, error) {
	reason := "write_failed"
	switch {
	case !out.RejectCode.IsZero():
		reason = "too_large"
	case pagedview.StorageFull(out.WriteErr):
		reason = "storage_full"
	}
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		reach = toolreach.Offered(nil)
	}
	notice, err := guidance.RenderGuidanceWithReach(ctx, reach, guidance.UtilityWorkerReportNotKeptRef, map[string]any{
		"reason": reason, "chars": chars, "max_chars": maxChars,
		"bytes": out.OriginalBytes, "max_bytes": tooloutput.EffectiveMaxSpillFileBytes(0),
	})
	if err != nil {
		return "", fmt.Errorf("say that a worker report was not kept: %w", err)
	}
	return notice, nil
}

func validateWorkerSummary(jobID string, ws *api.WorkerSummaryMeta) error {
	ws.DelegationID = strings.TrimSpace(ws.DelegationID)
	ws.LegID = strings.TrimSpace(ws.LegID)
	ws.WorkerID = strings.TrimSpace(ws.WorkerID)
	ws.ChildSessionID = strings.TrimSpace(ws.ChildSessionID)
	ws.AgentType = strings.TrimSpace(ws.AgentType)
	ws.Status = api.WorkerSummaryStatus(strings.TrimSpace(string(ws.Status)))
	ws.Envelope = strings.TrimSpace(ws.Envelope)
	if ws.WorkerID == "" || ws.AgentType == "" || ws.Status == "" || ws.Envelope == "" {
		return fmt.Errorf("worker summary identity, status, and envelope required")
	}
	if ws.ChildSessionID == "" && ws.Status != api.WorkerSummaryStatusCanceled && ws.Status != api.WorkerSummaryStatusHeld {
		return fmt.Errorf("worker summary child_session_id required")
	}
	if ws.WorkerID != jobID {
		return fmt.Errorf("worker summary job_id %q does not match %q", ws.WorkerID, jobID)
	}
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(ws.Envelope)
	if !ok {
		return fmt.Errorf("worker summary envelope invalid")
	}
	if env.AgentType != ws.AgentType || env.State != string(ws.Status) {
		return fmt.Errorf("worker summary envelope identity mismatch")
	}
	return nil
}

func populateSummaryRoundWire(ws *api.WorkerSummaryMeta, task *api.WorkerTask) {
	if ws == nil || task == nil {
		return
	}
	if ws.WorkerRecordID == "" {
		ws.WorkerRecordID = task.WorkerRecordID
	}
	if ws.WorkerName == "" {
		ws.WorkerName = task.WorkerName
	}
	if ws.Round == 0 && task.Round > 0 {
		ws.Round = task.Round
	}
	if task.Result != nil {
		if ws.NextRound == 0 && task.Result.NextRound > 0 {
			ws.NextRound = task.Result.NextRound
		}
		if ws.NextRefused == "" && task.Result.NextRefused != "" {
			ws.NextRefused = task.Result.NextRefused
		}
	}
	if ws.ResultHandle == "" {
		ws.ResultHandle = task.ResultHandle
	}
	if ws.ReviewOf == "" {
		ws.ReviewOf = task.ReviewOf
	}
}

// EnqueuedTaskToolMessageForJob finds a job's canonical dispatch row.
func EnqueuedTaskToolMessageForJob(msgs []api.Message, jobID string) (*api.Message, bool) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return nil, false
	}
	for i := range msgs {
		msg := &msgs[i]
		if !isRoundDispatchRow(msg) {
			continue
		}
		if strings.TrimSpace(msg.ToolResult.Dispatch.WorkerID) == jobID {
			return msg, true
		}
	}
	return nil, false
}

func owningAssistantToolCall(msgs []api.Message, toolCallID string) (string, api.ToolCall, bool) {
	toolCallID = strings.TrimSpace(toolCallID)
	if toolCallID == "" {
		return "", api.ToolCall{}, false
	}
	for i := range msgs {
		if msgs[i].Role != api.MessageRoleAssistant {
			continue
		}
		for _, call := range msgs[i].ToolCalls {
			if strings.TrimSpace(call.ID) == toolCallID {
				return msgs[i].ID, call, true
			}
		}
	}
	return "", api.ToolCall{}, false
}

// isRoundDispatchRow reports a tool result that started a worker round: a
// task dispatch, or an instruction that admitted a new round.
func isRoundDispatchRow(msg *api.Message) bool {
	if msg == nil || msg.Role != api.MessageRoleTool || msg.ToolResult == nil || msg.ToolResult.Dispatch == nil {
		return false
	}
	if strings.TrimSpace(msg.ToolResult.Dispatch.WorkerID) == "" {
		return false
	}
	return guidance.StartsWorkerRound(msg.ToolResult.Tool)
}
