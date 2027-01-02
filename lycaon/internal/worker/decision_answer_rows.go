package worker

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// DecisionAnswerRows applies the decision_answers relation: a coordinator's
// answer to one open question of a worker, which resumes the worker.
type DecisionAnswerRows struct {
	Database  db.Handle
	Queue     *SQLQueue
	Decisions sessiondecisions.Store
	Resolver  *SQLDecisionResolver
	// Workers refuses a worker that waits for no answer.
	Workers *workerops.Service
	// Shown has the questions that the coordinator's latest request showed.
	Shown interface {
		Has(sessionID, jobID string, req api.WorkerDecisionRequest) bool
	}
	// UserAnswered reports whether the user answered this question of the chat.
	UserAnswered func(ctx context.Context, sessionID, questionID string) (bool, error)
}

var (
	_ recordcommits.Service  = (*DecisionAnswerRows)(nil)
	_ recordcommits.Gated    = (*DecisionAnswerRows)(nil)
	_ recordcommits.Notified = (*DecisionAnswerRows)(nil)
	_ recordcommits.Preparer = (*DecisionAnswerRows)(nil)
)

const answerAccepted = "answered"

// givenAnswer is an answer with the question it was written for.
type givenAnswer struct {
	Worker     string                    `json:"worker"`
	Decision   api.WorkerDecisionRequest `json:"decision"`
	Answer     string                    `json:"answer"`
	ResolvedBy string                    `json:"resolved_by"`
}

// preparedAnswer carries the message that resumes the worker. Rendering reads
// the prompt packs, which must not happen inside the main transaction.
type preparedAnswer struct {
	givenAnswer
	Message api.Message `json:"message"`
}

// Prepare binds each answer to the question that is open under its request_id
// and writes the message that its worker will read.
func (s *DecisionAnswerRows) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		given, err := s.prepare(ctx, c, r)
		if err != nil {
			return nil, rowRefusal(r, err)
		}
		answer := preparedAnswer{givenAnswer: given}
		if answer.Message, err = DecisionAnswerMessage(ctx, given.Decision, given.Answer, given.ResolvedBy); err != nil {
			return nil, err
		}
		if out[i], err = literaljson.Marshal(answer); err != nil {
			return nil, fmt.Errorf("encode prepared answer: %w", err)
		}
	}
	return out, nil
}

func (s *DecisionAnswerRows) prepare(ctx context.Context, c recordcommits.Commit, r recordrelations.WriteRequest) (givenAnswer, error) {
	out := givenAnswer{ResolvedBy: DecisionResolvedByCoordinator}
	text, err := workerRowText(r, "answer")
	if err != nil {
		return out, err
	}
	if out.Answer = strings.TrimSpace(text); out.Answer == "" {
		return out, r.RefuseValue("answer", "value_required")
	}
	id, err := workerRowText(r, "request_id")
	if err != nil {
		return out, err
	}
	asked, err := s.asked(ctx, c.SessionID, id)
	if err != nil {
		return out, err
	}
	out.Worker = asked.Worker
	refuse := func(code policycode.Code) error {
		return &toolrejection.ToolReject{Code: code, Data: map[string]any{"worker": asked.Worker}}
	}
	if asked.LatestState != questionledgers.DecisionOpened {
		return out, refuse(policycode.DecisionNotFound)
	}
	job, unlock, err := s.Workers.Asking(ctx, rowActor(c), asked.Worker)
	if err != nil {
		return out, ToolRejectFromError(toolcontract.ToolCommand, asked.Worker, "", err)
	}
	unlock()
	var found bool
	if out.Decision, found, err = s.Decisions.GetByJob(ctx, job); err != nil {
		return out, fmt.Errorf("load decision: %w", err)
	}
	if !found || job != asked.JobID || out.Decision.DecisionID != asked.DecisionID {
		return out, refuse(policycode.DecisionNotFound)
	}
	if !s.Shown.Has(c.SessionID, job, out.Decision) {
		return out, refuse(policycode.DecisionNotShown)
	}
	// An offered option is chosen by its text or number; any other answer is
	// taken as written.
	if picked, ok := resolveDecisionOption(out.Answer, out.Decision.Options); ok {
		out.Answer = picked
	}
	relayed, err := workerRowText(r, "relayed_question_id")
	if err != nil || relayed == "" {
		return out, err
	}
	answered, err := s.UserAnswered(ctx, c.SessionID, relayed)
	if answered {
		out.ResolvedBy = DecisionResolvedByUser
	}
	return out, err
}

// asked returns the recorded question of one of the session's workers.
func (s *DecisionAnswerRows) asked(ctx context.Context, sessionID, requestID string) (questionledgers.DecisionRecord, error) {
	var records []questionledgers.DecisionRecord
	err := db.InReadSnapshot(ctx, s.Database, func(tx *sql.Tx) error {
		var err error
		records, err = questionledgers.ListDecisionsTx(ctx, tx, sessionID, false, requestID)
		return err
	})
	if err != nil {
		return questionledgers.DecisionRecord{}, err
	}
	if requestID == "" || len(records) != 1 {
		return questionledgers.DecisionRecord{}, &toolrejection.ToolReject{Code: policycode.DecisionNotFound, Data: map[string]any{"worker": ""}}
	}
	return records[0], nil
}

// Act states the answer that a completed request gives.
func (s *DecisionAnswerRows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	answer, err := decodeAnswer(r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	return recordcommits.Act{Args: map[string]any{"worker": answer.Worker, "answer": answer.Answer, "resolved_by": answer.ResolvedBy}}, nil
}

// Enter admits the answers against a stop of the session, because an answer
// resumes its worker.
func (s *DecisionAnswerRows) Enter(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) (func(), error) {
	leave, err := s.Queue.AdmitSession(ctx, c.SessionID)
	if err != nil {
		return nil, rowRefusal(requests[0], err)
	}
	return leave, nil
}

// Validate refuses an answer that was never completed. Whether its question is
// still open is decided when it is applied.
func (s *DecisionAnswerRows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decodeAnswer(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply gives each answer to its worker and lets the worker run again.
func (s *DecisionAnswerRows) Apply(ctx context.Context, tx *sql.Tx, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		answer, err := decodeAnswer(r)
		if err != nil {
			return nil, err
		}
		if err := s.Resolver.resolveTx(ctx, tx, answer.Decision, answer.Message); err != nil {
			return nil, rowRefusal(r, resolveRefusal(answer.Worker, err))
		}
		facts, err := literaljson.Marshal(answer.givenAnswer)
		if err != nil {
			return nil, err
		}
		out[i] = recordcommits.RowResult{RowID: answer.Decision.DecisionID, JobID: answer.Decision.WorkerID, Changed: true, Outcome: answerAccepted, Facts: facts}
	}
	return out, nil
}

// resolveRefusal gives a question that can no longer be answered its code.
func resolveRefusal(worker string, err error) error {
	data := map[string]any{"worker": worker}
	var state *DecisionStateError
	switch {
	case errors.Is(err, errDecisionMissing), errors.Is(err, errDecisionJobMismatch):
		return &toolrejection.ToolReject{Code: policycode.DecisionNotFound, Data: data}
	case errors.Is(err, errDecisionChanged):
		return &toolrejection.ToolReject{Code: policycode.DecisionChanged, Data: data}
	case errors.As(err, &state):
		data["status"] = state.Status
		return &toolrejection.ToolReject{Code: policycode.DecisionNotSuspended, Data: data}
	}
	return err
}

// Committed wakes the workers that were answered.
func (s *DecisionAnswerRows) Committed(ctx context.Context, _ recordcommits.Commit, rows []recordcommits.RowResult) {
	for _, row := range rows {
		var answer givenAnswer
		if json.Unmarshal(row.Facts, &answer) == nil {
			s.Resolver.announce(ctx, answer.Decision)
		}
	}
}

func decodeAnswer(r recordrelations.WriteRequest) (preparedAnswer, error) {
	var answer preparedAnswer
	if r.Op != recordrelations.RequestInsert {
		return answer, unknownWorkerOperation(r)
	}
	if err := json.Unmarshal(r.Prepared, &answer); err != nil {
		return answer, fmt.Errorf("%w: answer %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	if answer.Message.Content == "" {
		return answer, fmt.Errorf("%w: answer %d has no message for its worker", recordcommits.ErrPreparedUnreadable, r.Position)
	}
	return answer, nil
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

// Who answered a worker's question, as its answer records.
const (
	DecisionResolvedByCoordinator = "coordinator"
	DecisionResolvedByUser        = "user"
)

// DecisionAnswerMessage renders the resume message for a resolved decision. It
// repeats the question, because the worker's history can be compacted past the
// call that asked it. Its content is what the worker's model reads; its kind and
// workflow feedback carry the question and answer for every other reader.
func DecisionAnswerMessage(ctx context.Context, decision api.WorkerDecisionRequest, chosen, resolvedBy string) (api.Message, error) {
	content, err := guidance.RenderGuidance(ctx, "utility/worker-decision-answer", map[string]any{
		"question": decision.Question, "answer": chosen, "user": resolvedBy == DecisionResolvedByUser,
	})
	if err != nil {
		return api.Message{}, fmt.Errorf("render the answer to worker %s: %w", decision.WorkerID, err)
	}
	responseType := api.FeedbackResponseText
	if len(decision.Options) > 0 {
		responseType = api.FeedbackResponseSingleChoice
	}
	return api.Message{
		Role:    api.MessageRoleUser,
		Content: content,
		Kind:    api.MessageKindWorkerDecisionAnswer,
		WorkflowFeedback: &api.WorkflowFeedbackMeta{
			Prompt:       decision.Question,
			ResponseType: responseType,
			Options:      append([]string(nil), decision.Options...),
			AllowOther:   len(decision.Options) > 0,
			Answer:       chosen,
			ResolvedBy:   resolvedBy,
		},
	}, nil
}

// DecisionAnswerFromMessage returns the question and answer a decision answer
// row carries.
func DecisionAnswerFromMessage(message api.Message) (api.WorkflowFeedbackMeta, bool) {
	if message.Kind != api.MessageKindWorkerDecisionAnswer || message.WorkflowFeedback == nil {
		return api.WorkflowFeedbackMeta{}, false
	}
	return *message.WorkflowFeedback, true
}
