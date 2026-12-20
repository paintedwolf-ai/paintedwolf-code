package workerresults

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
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
	Get(string) (*api.WorkerTask, bool)
}
type CloseoutRecovery interface {
	ResumeWork(context.Context, string)
}

type Cards struct {
	closeouts  CloseoutRecovery
	messages   MessageReader
	transcript TranscriptWriter
	queue      TaskLookup
	names      workercompletion.WorkerNames
}

// SetWorkerNames names the worker a held job's round belongs to.
func (m *Cards) SetWorkerNames(names workercompletion.WorkerNames) { m.names = names }

func NewCards(messages MessageReader, transcript TranscriptWriter, queue TaskLookup, closeouts CloseoutRecovery) *Cards {
	return &Cards{messages: messages, transcript: transcript, queue: queue, closeouts: closeouts}
}
func (m *Cards) SetQueue(queue TaskLookup) { m.queue = queue }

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
	}, nil)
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

// Project appends a committed worker result to the transcript without mutating
// the persisted dispatch row or its tool-call pairing.
func (m *Cards) Project(ctx context.Context, parentID, jobID string, ws *api.WorkerSummaryMeta) error {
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
	var task *api.WorkerTask
	if m.queue != nil {
		if found, ok := m.queue.Get(jobID); ok && found != nil {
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
			in.ToolCallID = task.SourceToolCallID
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
	if err := m.transcript.Append(ctx, parentID, workerCompletionMessage(parentID, jobID, ws)); err != nil {
		if errors.Is(err, store.ErrDuplicateMessageID) {
			return nil
		}
		return err
	}
	return nil
}

const workerCompletionMessageNamespace = "worker.completion.summary"

// WorkerCompletionMessageID returns the deterministic message identity for a
// durable worker outcome so retries and concurrent replays deduplicate
// atomically on the transcript primary key:
//   - Terminal outcomes (complete, partial, failed, canceled, open) are scoped
//     strictly to (parentID, jobID, "terminal") because each worker_jobs row
//     commits at most one terminal outcome, keeping identity invariant even if
//     mutable MergeStatus, delivery.Evaluate state/digest, or queue metadata
//     differ on replay.
//   - Non-terminal needs_decision observations hash the immutable decision
//     request payload so sequential decisions on the same job never collapse
//     while replaying the same decision deduplicates atomically.
//   - Non-terminal held observations hash the immutable hold proof snapshot
//     (produced solely from HoldInput without merge/delivery evaluation) so
//     sequential holds after resume never collapse while replaying the same
//     hold deduplicates atomically.
func WorkerCompletionMessageID(parentID, jobID string, ws *api.WorkerSummaryMeta) string {
	key := workerCompletionMessageNamespace + ":" +
		strings.TrimSpace(parentID) + ":" +
		strings.TrimSpace(jobID)
	if ws != nil {
		switch ws.Status {
		case api.WorkerSummaryStatusNeedsDecision:
			key += ":needs_decision:" + durableDecisionOutcomeDigest(ws.Envelope)
		case api.WorkerSummaryStatusHeld:
			key += ":held:" + durableHoldOutcomeDigest(ws.Envelope)
		default:
			key += ":terminal"
		}
	} else {
		key += ":terminal"
	}
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
}

func durableDecisionOutcomeDigest(envelope string) string {
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(envelope)
	if !ok {
		sum := sha256.Sum256([]byte(strings.TrimSpace(envelope)))
		return hex.EncodeToString(sum[:])
	}
	payload, _ := json.Marshal(struct {
		Decision *api.WorkerDecisionRequest `json:"decision,omitempty"`
		Summary  string                     `json:"summary,omitempty"`
	}{
		Decision: env.DecisionRequest,
		Summary:  strings.TrimSpace(env.Summary),
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func durableHoldOutcomeDigest(envelope string) string {
	env, ok := workercompletion.ParseWorkerCompletionEnvelope(envelope)
	if !ok {
		sum := sha256.Sum256([]byte(strings.TrimSpace(envelope)))
		return hex.EncodeToString(sum[:])
	}
	payload, _ := json.Marshal(struct {
		ReceiptCount   int      `json:"receipt_count"`
		WorkspaceDirty bool     `json:"workspace_dirty"`
		ChangedPaths   []string `json:"changed_paths,omitempty"`
		MutationTools  []string `json:"mutation_tools,omitempty"`
		SurveyTools    []string `json:"survey_tools,omitempty"`
	}{
		ReceiptCount:   env.Proof.ReceiptCount,
		WorkspaceDirty: env.Proof.WorkspaceDirty,
		ChangedPaths:   env.Proof.ChangedPaths,
		MutationTools:  env.Proof.MutationTools,
		SurveyTools:    env.Proof.SurveyTools,
	})
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

func workerCompletionMessage(parentID, jobID string, ws *api.WorkerSummaryMeta) api.Message {
	envelope := strings.TrimSpace(ws.Envelope)
	return api.Message{
		ID:            WorkerCompletionMessageID(parentID, jobID, ws),
		Role:          api.MessageRoleUser,
		Origin:        api.MessageOriginHost,
		Authority:     api.ContentAuthorityNone,
		TrustTier:     api.ContentTrustTierTrusted,
		Visibility:    api.MessageVisibilityInternal,
		WorkerID:      strings.TrimSpace(jobID),
		Content:       envelope,
		WorkerSummary: ws,
		SourceContext: ws.SourceContext,
		// Preserve completion structure during context compaction.
		Diet: &api.MessageDiet{Stamp: compaction.DietStampPreserveStructure, Source: api.MessageDietSourceWorkerEnvelope},
	}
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
