package worker

import (
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/guidance"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	DecisionNotFoundCode = "DECISION_NOT_FOUND"
)

// AnswerDecisionService resolves worker decisions.
type AnswerDecisionService struct {
	Queue     WorkerQueue
	Decisions sessiondecisions.Store
	Resolver  DecisionResolver
	Reject    *guidance.StaticRejectFormatter
	// Shown takes the question a coordinator request showed for a job.
	Shown interface {
		Take(sessionID, jobID string, req api.WorkerDecisionRequest) bool
	}
}

// DecisionNotShownCode refuses an answer to a question the coordinator's
// request did not show, or showed and already had answered.
const DecisionNotShownCode = "DECISION_NOT_SHOWN"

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
		resolvedBy = "coordinator"
	}
	switch resolvedBy {
	case "coordinator", "user":
	default:
		return AnswerDecisionResult{}, fmt.Errorf("resolved_by must be coordinator or user")
	}
	if s == nil || s.Queue == nil || s.Decisions == nil || s.Resolver == nil || s.Shown == nil {
		return AnswerDecisionResult{}, fmt.Errorf("answer decision not configured")
	}
	if jobID == "" {
		return AnswerDecisionResult{}, s.reject(DecisionNotFoundCode, map[string]any{"worker": worker})
	}
	if option == "" {
		return AnswerDecisionResult{}, fmt.Errorf("answer is required")
	}
	task, ok := s.Queue.Get(jobID)
	if !ok || task == nil {
		return AnswerDecisionResult{}, s.reject(DecisionNotFoundCode, map[string]any{"worker": worker})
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
		return AnswerDecisionResult{}, s.reject(DecisionNotFoundCode, map[string]any{"worker": worker})
	}
	if !s.Shown.Take(sessionID, jobID, dec) {
		return AnswerDecisionResult{}, s.reject(DecisionNotShownCode, map[string]any{"worker": worker})
	}
	// An offered option is chosen by its text or number; any other answer is
	// taken as written.
	chosen := option
	if picked, ok := resolveDecisionOption(option, dec.Options); ok {
		chosen = picked
	}
	err = s.Resolver.Resolve(ctx, dec, DecisionAnswerMessage(chosen, resolvedBy))
	if err != nil {
		if errors.Is(err, errDecisionMissing) || errors.Is(err, errDecisionJobMismatch) {
			return AnswerDecisionResult{}, s.reject(DecisionNotFoundCode, map[string]any{"worker": worker})
		}
		if errors.Is(err, errDecisionChanged) {
			return AnswerDecisionResult{}, s.reject("DECISION_CHANGED", map[string]any{"worker": worker})
		}
		var stateErr *DecisionStateError
		if errors.As(err, &stateErr) {
			return AnswerDecisionResult{}, s.reject("DECISION_NOT_SUSPENDED", map[string]any{"worker": worker, "status": stateErr.Status})
		}
		return AnswerDecisionResult{}, err
	}
	return AnswerDecisionResult{JobID: jobID, Option: chosen, ResolvedBy: resolvedBy}, nil
}

func (s *AnswerDecisionService) reject(code string, data map[string]any) error {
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

// These prefixes identify host-authored decision answers.
const (
	DecisionAnswerCoordinator = "Coordinator decision"
	DecisionAnswerUser        = "User decision (relayed by coordinator)"
	decisionAnswerContinue    = "Continue the task with this choice."
)

// DecisionAnswerMessage renders the resume message for a resolved decision.
func DecisionAnswerMessage(chosen, resolvedBy string) api.Message {
	provenance := DecisionAnswerCoordinator
	if resolvedBy == "user" {
		provenance = DecisionAnswerUser
	}
	return api.Message{
		Role:    api.MessageRoleUser,
		Kind:    api.MessageKindWorkerDecisionAnswer,
		Content: provenance + ": " + chosen + "\n" + decisionAnswerContinue,
	}
}

// DecisionAnswerFromMessage reads a decision answer row back through the
// grammar DecisionAnswerMessage writes; the row's kind declares it.
func DecisionAnswerFromMessage(message api.Message) (option, resolvedBy string, ok bool) {
	if message.Kind != api.MessageKindWorkerDecisionAnswer {
		return "", "", false
	}
	first, _, _ := strings.Cut(message.Content, "\n")
	for prefix, by := range map[string]string{DecisionAnswerCoordinator: "coordinator", DecisionAnswerUser: "user"} {
		if rest, found := strings.CutPrefix(first, prefix+": "); found {
			return rest, by, true
		}
	}
	return "", "", false
}
