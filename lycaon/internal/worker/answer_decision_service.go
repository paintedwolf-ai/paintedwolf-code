package worker

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// AnswerDecisionService resolves worker decisions.
type AnswerDecisionService struct {
	Queue     WorkerQueue
	Tasks     WorkerTasks
	Decisions sessiondecisions.Store
	Resolver  DecisionResolver
	Reject    *guidance.StaticRejectFormatter
	// Shown takes the question a coordinator request showed for a job.
	Shown interface {
		Take(sessionID, jobID string, req api.WorkerDecisionRequest) bool
	}
}

// AnswerDecisionResult identifies the resolved choice.
type AnswerDecisionResult struct {
	JobID      string
	Option     string
	ResolvedBy string
}

// AnswerJob resolves the pending decision of a worker's round on jobID.
// Rejections name the worker; the coordinator addresses workers by name.
func (s *AnswerDecisionService) AnswerJob(ctx context.Context, sessionID, worker, jobID, option, resolvedBy string) (AnswerDecisionResult, error) {
	sessionID = strings.TrimSpace(sessionID)
	jobID = strings.TrimSpace(jobID)
	option = strings.TrimSpace(option)
	resolvedBy = strings.TrimSpace(resolvedBy)
	if resolvedBy == "" {
		resolvedBy = DecisionResolvedByCoordinator
	}
	switch resolvedBy {
	case DecisionResolvedByCoordinator, DecisionResolvedByUser:
	default:
		return AnswerDecisionResult{}, fmt.Errorf("resolved_by must be coordinator or user")
	}
	if s == nil || s.Queue == nil || s.Tasks == nil || s.Decisions == nil || s.Resolver == nil || s.Shown == nil {
		return AnswerDecisionResult{}, fmt.Errorf("answer decision not configured")
	}
	if jobID == "" {
		return AnswerDecisionResult{}, s.reject(policycode.DecisionNotFound, map[string]any{"worker": worker})
	}
	if option == "" {
		return AnswerDecisionResult{}, fmt.Errorf("answer is required")
	}
	task, ok, err := s.Tasks.ReadTask(ctx, jobID)
	if err != nil {
		return AnswerDecisionResult{}, fmt.Errorf("load worker job: %w", err)
	}
	if !ok || task == nil {
		return AnswerDecisionResult{}, s.reject(policycode.DecisionNotFound, map[string]any{"worker": worker})
	}
	if strings.TrimSpace(task.ParentSessionID) != sessionID {
		return AnswerDecisionResult{}, fmt.Errorf("job %q belongs to another session", jobID)
	}
	child := strings.TrimSpace(task.ChildSessionID)
	if child == "" {
		return AnswerDecisionResult{}, fmt.Errorf("job %q has no worker session to resume", jobID)
	}
	dec, ok, err := s.Decisions.Get(ctx, child)
	if err != nil {
		return AnswerDecisionResult{}, fmt.Errorf("load decision: %w", err)
	}
	if !ok || dec.WorkerID != jobID {
		return AnswerDecisionResult{}, s.reject(policycode.DecisionNotFound, map[string]any{"worker": worker})
	}
	if !s.Shown.Take(sessionID, jobID, dec) {
		return AnswerDecisionResult{}, s.reject(policycode.DecisionNotShown, map[string]any{"worker": worker})
	}
	// An offered option is chosen by its text or number; any other answer is
	// taken as written.
	chosen := option
	if picked, ok := resolveDecisionOption(option, dec.Options); ok {
		chosen = picked
	}
	err = s.Resolver.Resolve(ctx, dec, DecisionAnswerMessage(dec, chosen, resolvedBy))
	if err != nil {
		if errors.Is(err, errDecisionMissing) || errors.Is(err, errDecisionJobMismatch) {
			return AnswerDecisionResult{}, s.reject(policycode.DecisionNotFound, map[string]any{"worker": worker})
		}
		if errors.Is(err, errDecisionChanged) {
			return AnswerDecisionResult{}, s.reject(policycode.DecisionChanged, map[string]any{"worker": worker})
		}
		var stateErr *DecisionStateError
		if errors.As(err, &stateErr) {
			return AnswerDecisionResult{}, s.reject(policycode.DecisionNotSuspended, map[string]any{"worker": worker, "status": stateErr.Status})
		}
		return AnswerDecisionResult{}, err
	}
	return AnswerDecisionResult{JobID: jobID, Option: chosen, ResolvedBy: resolvedBy}, nil
}

func (s *AnswerDecisionService) reject(code policycode.Code, data map[string]any) error {
	var formatter *guidance.StaticRejectFormatter
	if s != nil {
		formatter = s.Reject
	}
	return toolrejection.FormatDecisionReject(code, data, formatter)
}

// resolveDecisionOption accepts an option's text or a one-based index. Text wins,
// so a numeric option is not read as an index.
func resolveDecisionOption(input string, options []string) (string, bool) {
	input = strings.TrimSpace(input)
	for _, o := range options {
		if strings.EqualFold(strings.TrimSpace(o), input) {
			return o, true
		}
	}
	if n, err := strconv.Atoi(input); err == nil && n >= 1 && n <= len(options) {
		return options[n-1], true
	}
	return "", false
}

// Who answered a worker's decision, as recorded on its answer row.
const (
	DecisionResolvedByCoordinator = "coordinator"
	DecisionResolvedByUser        = "user"
)

// The worker's model reads the answer as this prose.
const (
	decisionAnswerCoordinator = "Coordinator decision"
	decisionAnswerUser        = "User decision (relayed by coordinator)"
	decisionAnswerContinue    = "Continue the task with this choice."
)

// DecisionAnswerMessage renders the resume message for a resolved decision. It
// repeats the question, because a process can end before the worker's own call
// has a result, and a call without one is not shown to the model. Its
// content is what the worker's model reads; its kind and workflow feedback
// carry the question and answer for every other reader.
func DecisionAnswerMessage(decision api.WorkerDecisionRequest, chosen, resolvedBy string) api.Message {
	provenance := decisionAnswerCoordinator
	if resolvedBy == DecisionResolvedByUser {
		provenance = decisionAnswerUser
	}
	responseType := api.FeedbackResponseText
	if len(decision.Options) > 0 {
		responseType = api.FeedbackResponseSingleChoice
	}
	return api.Message{
		Role:    api.MessageRoleUser,
		Content: "Your question: " + decision.Question + "\n" + provenance + ": " + chosen + "\n" + decisionAnswerContinue,
		Kind:    api.MessageKindWorkerDecisionAnswer,
		WorkflowFeedback: &api.WorkflowFeedbackMeta{
			Prompt:       decision.Question,
			ResponseType: responseType,
			Options:      append([]string(nil), decision.Options...),
			AllowOther:   len(decision.Options) > 0,
			Answer:       chosen,
			ResolvedBy:   resolvedBy,
		},
	}
}

// DecisionAnswerFromMessage returns the question and answer a decision answer
// row carries.
func DecisionAnswerFromMessage(message api.Message) (api.WorkflowFeedbackMeta, bool) {
	if message.Kind != api.MessageKindWorkerDecisionAnswer || message.WorkflowFeedback == nil {
		return api.WorkflowFeedbackMeta{}, false
	}
	return *message.WorkflowFeedback, true
}
