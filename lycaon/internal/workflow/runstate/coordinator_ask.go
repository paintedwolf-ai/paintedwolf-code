package runstate

import (
	"fmt"
	"slices"
	"strings"
	"time"

	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/pkg/api"
)

// CoordinatorAskVar stores the durable coordinator ask.
const CoordinatorAskVar = "coordinator_ask"

// answeredAsksVar keeps the answered questions of the run, except for an ask
// that is still in CoordinatorAskVar.
const answeredAsksVar = "answered_asks"

type CoordinatorAskState string

const (
	CoordinatorAskPending    CoordinatorAskState = "pending"
	CoordinatorAskAnswered   CoordinatorAskState = "answered"
	CoordinatorAskCanceled   CoordinatorAskState = "canceled"
	CoordinatorAskSuperseded CoordinatorAskState = "superseded"
)

// CoordinatorAsk is the durable record of a question to a person. A question
// that the workflow itself asked has no ToolCallID; its ID is the phase or the
// intake key.
type CoordinatorAsk struct {
	ID             string `json:"id"`
	RunID          string `json:"run_id"`
	IssuedRevision int64  `json:"issued_revision"`
	Prompt         string `json:"prompt"`
	// ResponseType is the question's requested answer form; it never changes.
	ResponseType api.FeedbackResponseType `json:"response_type"`
	// AnswerType is the form the person answered in, set at resolution: a
	// secure question may receive an ordinary text answer.
	AnswerType     api.FeedbackResponseType     `json:"answer_type,omitempty"`
	Options        []string                     `json:"options,omitempty"`
	AllowOther     bool                         `json:"allow_other"`
	ArtifactID     string                       `json:"artifact_id,omitempty"`
	ArtifactIDs    []string                     `json:"artifact_ids,omitempty"`
	Purpose        string                       `json:"purpose"`
	ToolCallID     string                       `json:"tool_call_id"`
	CardMessageID  string                       `json:"card_message_id,omitempty"`
	InputDigest    string                       `json:"input_digest"`
	Secret         *workflowdef.SecretInputSpec `json:"secret,omitempty"`
	SecretVariable string                       `json:"secret_variable,omitempty"`
	State          CoordinatorAskState          `json:"state"`
	Response       string                       `json:"response,omitempty"`
	Choices        []string                     `json:"choices,omitempty"`
	ResolvedBy     string                       `json:"resolved_by,omitempty"`
	// ResolvedByPersonID names the person who answered.
	ResolvedByPersonID string     `json:"resolved_by_person_id,omitempty"`
	ClosedReason       string     `json:"closed_reason,omitempty"`
	CreatedAt          time.Time  `json:"created_at"`
	AnsweredAt         *time.Time `json:"answered_at,omitempty"`
}

func CoordinatorAskFromVars(vars map[string]any) (CoordinatorAsk, bool) {
	raw, _ := vars[CoordinatorAskVar].(map[string]any)
	return coordinatorAskFromRecord(raw)
}

// AnsweredAsks returns every answered question of the run, oldest first.
func AnsweredAsks(vars map[string]any) []CoordinatorAsk {
	records := append(answeredRecords(vars), vars[CoordinatorAskVar])
	var asks []CoordinatorAsk
	for _, record := range records {
		raw, _ := record.(map[string]any)
		if ask, ok := coordinatorAskFromRecord(raw); ok && ask.State == CoordinatorAskAnswered {
			asks = append(asks, ask)
		}
	}
	return asks
}

func coordinatorAskFromRecord(raw map[string]any) (CoordinatorAsk, bool) {
	ask := CoordinatorAsk{
		ID: strings.TrimSpace(StringValue(raw["id"])), RunID: strings.TrimSpace(StringValue(raw["run_id"])),
		Prompt: strings.TrimSpace(StringValue(raw["prompt"])), ResponseType: api.FeedbackResponseType(strings.TrimSpace(StringValue(raw["response_type"]))),
		Options: CleanAskOptions(StringSlice(raw["options"])), AllowOther: BoolValue(raw["allow_other"]),
		ArtifactID: strings.TrimSpace(StringValue(raw["artifact_id"])), ArtifactIDs: CleanAskOptions(StringSlice(raw["artifact_ids"])),
		Purpose: strings.TrimSpace(StringValue(raw["purpose"])), ToolCallID: strings.TrimSpace(StringValue(raw["tool_call_id"])),
		CardMessageID: strings.TrimSpace(StringValue(raw["card_message_id"])),
		InputDigest:   strings.TrimSpace(StringValue(raw["input_digest"])), State: CoordinatorAskState(strings.TrimSpace(StringValue(raw["state"]))),
		Response: strings.TrimSpace(StringValue(raw["response"])), SecretVariable: strings.TrimSpace(StringValue(raw["secret_variable"])), Choices: CleanAskOptions(StringSlice(raw["choices"])),
		ResolvedBy: strings.TrimSpace(StringValue(raw["resolved_by"])), ResolvedByPersonID: strings.TrimSpace(StringValue(raw["resolved_by_person_id"])),
		ClosedReason: strings.TrimSpace(StringValue(raw["closed_reason"])),
		AnswerType:   api.FeedbackResponseType(strings.TrimSpace(StringValue(raw["answer_type"]))),
	}
	if ask.State == CoordinatorAskAnswered && !slices.Contains(api.AllFeedbackResponseTypeValues(), ask.AnswerType) {
		return CoordinatorAsk{}, false
	}
	if secret, ok := raw["secret"].(map[string]any); ok {
		ask.Secret = &workflowdef.SecretInputSpec{
			Name: strings.TrimSpace(StringValue(secret["name"])), Variable: strings.TrimSpace(StringValue(secret["variable"])),
			Purpose: strings.TrimSpace(StringValue(secret["purpose"])),
			Scope:   strings.TrimSpace(StringValue(secret["scope"])),
		}
		switch n := secret["agent_use_ttl_seconds"].(type) {
		case float64:
			ask.Secret.AgentUseTTLSeconds = int64(n)
		case int64:
			ask.Secret.AgentUseTTLSeconds = n
		}
	}
	if ask.ID == "" || ask.RunID == "" || ask.Prompt == "" || ask.State == "" {
		return CoordinatorAsk{}, false
	}
	if v, ok := raw["issued_revision"].(float64); ok {
		ask.IssuedRevision = int64(v)
	} else if v, ok := raw["issued_revision"].(int64); ok {
		ask.IssuedRevision = v
	}
	if rawCreated := strings.TrimSpace(StringValue(raw["created_at"])); rawCreated != "" {
		ask.CreatedAt, _ = time.Parse(time.RFC3339Nano, rawCreated)
	}
	if rawAnswered := strings.TrimSpace(StringValue(raw["answered_at"])); rawAnswered != "" {
		if answeredAt, err := time.Parse(time.RFC3339Nano, rawAnswered); err == nil {
			ask.AnsweredAt = &answeredAt
		}
	}
	return ask, true
}

func SetCoordinatorAsk(vars map[string]any, ask CoordinatorAsk) map[string]any {
	vars = CloneVars(vars)
	if earlier, ok := CoordinatorAskFromVars(vars); ok && earlier.ID != ask.ID && earlier.State == CoordinatorAskAnswered {
		vars[answeredAsksVar] = append(answeredRecords(vars), vars[CoordinatorAskVar])
	}
	vars[CoordinatorAskVar] = coordinatorAskRecord(ask)
	return vars
}

// AnswerWorkflowQuestion records the answer to a question that the workflow
// itself asked, while that question is still pending under key.
func AnswerWorkflowQuestion(vars map[string]any, runID, key string, answer CoordinatorAsk) (map[string]any, CoordinatorAsk) {
	asked := pendingQuestion(vars, key)
	now := time.Now().UTC()
	answer.ID, answer.RunID, answer.State, answer.AnsweredAt = key, runID, CoordinatorAskAnswered, &now
	answer.Prompt, answer.Options, answer.CreatedAt = asked.Prompt, asked.Options, asked.CreatedAt
	answer.CardMessageID = asked.CardMessageID
	answer.ResponseType = answer.AnswerType
	vars = CloneVars(vars)
	vars[answeredAsksVar] = append(answeredRecords(vars), coordinatorAskRecord(answer))
	return vars, answer
}

func pendingQuestion(vars map[string]any, key string) CoordinatorAsk {
	bucket := "user_decision"
	if FeedbackPending(vars, key) {
		bucket = "user_feedback"
	}
	asks, _ := vars[bucket].(map[string]any)
	entry, _ := asks[key].(map[string]any)
	return CoordinatorAsk{
		Prompt:        strings.TrimSpace(StringValue(entry["prompt"])),
		Options:       StringSlice(entry["options"]),
		CardMessageID: strings.TrimSpace(StringValue(vars[announcementMessageIDVar(key)])),
		CreatedAt:     RequestedAt(vars, bucket, key),
	}
}

func answeredRecords(vars map[string]any) []any {
	records, _ := vars[answeredAsksVar].([]any)
	return slices.Clone(records)
}

// SecretInputRecord is the metadata of a protected answer as a question's row,
// its approval and the run's variables state it.
func SecretInputRecord(secret workflowdef.SecretInputSpec) map[string]any {
	return map[string]any{
		"name": secret.Name, "variable": secret.Variable, "purpose": secret.Purpose, "scope": secret.Scope,
		"agent_use_ttl_seconds": secret.AgentUseTTLSeconds,
	}
}

func coordinatorAskRecord(ask CoordinatorAsk) map[string]any {
	record := map[string]any{
		"id": ask.ID, "run_id": ask.RunID, "issued_revision": ask.IssuedRevision,
		"prompt": ask.Prompt, "response_type": string(ask.ResponseType), "options": append([]string(nil), ask.Options...),
		"allow_other": ask.AllowOther, "artifact_id": ask.ArtifactID, "artifact_ids": append([]string(nil), ask.ArtifactIDs...),
		"purpose": ask.Purpose, "tool_call_id": ask.ToolCallID, "input_digest": ask.InputDigest,
		"state": string(ask.State), "response": ask.Response, "secret_variable": ask.SecretVariable, "choices": append([]string(nil), ask.Choices...),
		"resolved_by": ask.ResolvedBy, "resolved_by_person_id": ask.ResolvedByPersonID, "closed_reason": ask.ClosedReason,
		"created_at": ask.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	if ask.CardMessageID != "" {
		record["card_message_id"] = ask.CardMessageID
	}
	if ask.AnswerType != "" {
		record["answer_type"] = string(ask.AnswerType)
	}
	if ask.Secret != nil {
		record["secret"] = SecretInputRecord(*ask.Secret)
	}
	if ask.AnsweredAt != nil {
		record["answered_at"] = ask.AnsweredAt.UTC().Format(time.RFC3339Nano)
	}
	return record
}

func CoordinatorAskPendingFromVars(vars map[string]any) (CoordinatorAsk, bool) {
	ask, ok := CoordinatorAskFromVars(vars)
	return ask, ok && ask.State == CoordinatorAskPending
}

func PendingCoordinatorAskAPI(vars map[string]any) (api.PendingFeedback, bool) {
	ask, ok := CoordinatorAskPendingFromVars(vars)
	if !ok {
		return api.PendingFeedback{}, false
	}
	return api.PendingFeedback{
		PhaseID: ask.ID, Prompt: ask.Prompt, ResponseType: ask.ResponseType,
		Options: append([]string(nil), ask.Options...), AllowOther: ask.AllowOther,
		ArtifactID: ask.ArtifactID, ArtifactIDs: append([]string(nil), ask.ArtifactIDs...), Purpose: ask.Purpose,
		Secret:         SecretInputMeta(ask.Secret),
		IssuedRevision: ask.IssuedRevision,
	}, true
}

func ValidateCoordinatorAskForResolution(run *api.WorkflowRun, ask CoordinatorAsk, requestID string) error {
	if ask.State != CoordinatorAskPending || ask.ID != strings.TrimSpace(requestID) {
		return ErrFeedbackNotPending
	}
	if run == nil || run.Status != api.WorkflowRunStatusRunning || ask.RunID != run.ID {
		return fmt.Errorf("%w: ask %s is stale", ErrRevisionConflict, ask.ID)
	}
	return nil
}

func StringValue(v any) string { s, _ := v.(string); return s }
func BoolValue(v any) bool     { b, _ := v.(bool); return b }

func StringSlice(v any) []string {
	switch items := v.(type) {
	case []string:
		return append([]string(nil), items...)
	case []any:
		out := make([]string, 0, len(items))
		for _, item := range items {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func CleanAskOptions(options []string) []string {
	out := make([]string, 0, len(options))
	seen := make(map[string]struct{}, len(options))
	for _, o := range options {
		if o = strings.TrimSpace(o); o != "" {
			if _, exists := seen[o]; exists {
				continue
			}
			seen[o] = struct{}{}
			out = append(out, o)
		}
	}
	return out
}
