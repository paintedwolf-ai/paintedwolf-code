package inputs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// QuestionRows applies the user_questions relation: a question of the session's
// agent to a person.
type QuestionRows struct {
	Asks *Asks
	// Deliver wakes the delivery of the events that Apply wrote.
	Deliver func()
}

var (
	_ recordcommits.Service  = (*QuestionRows)(nil)
	_ recordcommits.Gated    = (*QuestionRows)(nil)
	_ recordcommits.Notified = (*QuestionRows)(nil)
	_ recordcommits.Preparer = QuestionPreparer{}
)

const questionAsked = "asked"

// QuestionPreparer completes the questions of one tool call. Image paths
// resolve under the read floor of the call.
type QuestionPreparer struct {
	Asks     *Asks
	Boundary *sandbox.Boundary
	Tool     tools.ToolContext
}

// Prepare checks each question before anyone approves it. The images of a
// question that was prepared before are the ones that were approved. Its copies of
// workspace images stay when the question is denied.
func (p QuestionPreparer) Prepare(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		if len(r.Prepared) > 0 {
			out[i] = r.Prepared
			continue
		}
		if p.Tool.Turn.CitationRepair {
			return nil, r.Refuse(policycode.AskUserDuringCitationRepair, nil)
		}
		req, err := questionRequest(r)
		if err != nil {
			return nil, err
		}
		req.ToolCallID, req.WorkspaceImages = c.ToolCallID, WorkspaceImageReaderForBoundary(p.Boundary, p.Tool)
		question, _, err := p.Asks.prepareQuestion(ctx, c.SessionID, req)
		if err != nil {
			return nil, questionRefusal(r, err)
		}
		if out[i], err = json.Marshal(question); err != nil {
			return nil, fmt.Errorf("encode question: %w", err)
		}
	}
	return out, nil
}

func questionRequest(r recordrelations.WriteRequest) (UserInputRequest, error) {
	req := UserInputRequest{
		Prompt: r.Text("question"), Purpose: r.Text("purpose"),
		ResponseType: api.FeedbackResponseType(r.Text("response_type")),
	}
	var err error
	if req.Options, err = r.Texts("options"); err != nil {
		return req, err
	}
	if req.Artifacts, err = r.Texts("artifacts"); err != nil {
		return req, err
	}
	if r.Values["secret"] == nil {
		return req, nil
	}
	var secret map[string]any
	if json.Unmarshal([]byte(r.Text("secret")), &secret) != nil {
		return req, r.RefuseValue("secret", "json_object_required")
	}
	req.Secret, err = parseSecretInputSpec(secret)
	return req, questionRefusal(r, err)
}

// questionRefusal makes a refused question a decision about its row. An error
// that decides nothing stays as it is.
func questionRefusal(r recordrelations.WriteRequest, err error) error {
	if ask, ok := errors.AsType[*AskUserReject](err); ok {
		return r.Refuse(ask.Code, ask.Data)
	}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		return r.Refuse(reject.Code, reject.Data)
	}
	return err
}

// Act states the question that a completed row asks.
func (s *QuestionRows) Act(r recordrelations.WriteRequest) (recordcommits.Act, error) {
	q, err := decodeQuestion(r)
	if err != nil {
		return recordcommits.Act{}, err
	}
	args := map[string]any{"question": q.Prompt, "response_type": string(q.ResponseType)}
	if len(q.Options) > 0 {
		args["options"] = q.Options
	}
	if q.ArtifactID != "" {
		args["artifacts"] = []string{q.ArtifactID}
	} else if len(q.ArtifactIDs) > 0 {
		args["artifacts"] = q.ArtifactIDs
	}
	if q.Secret != nil {
		args["secret"] = map[string]any{
			"name": q.Secret.Name, "variable": q.Secret.Variable, "purpose": q.Secret.Purpose,
			"scope": q.Secret.Scope, "agent_use_ttl_seconds": q.Secret.AgentUseTTLSeconds,
		}
	} else {
		args["purpose"] = q.Purpose
	}
	return recordcommits.Act{Args: args}, nil
}

// Enter holds the session's active run, which the question is stored on.
func (s *QuestionRows) Enter(ctx context.Context, c recordcommits.Commit, requests []recordrelations.WriteRequest) (func(), error) {
	_, leave, err := s.Asks.enterQuestion(ctx, c.SessionID)
	if err != nil {
		return nil, questionRefusal(requests[0], err)
	}
	return leave, nil
}

// Validate refuses a question that was never completed. Whether another one
// waits is decided when it is applied.
func (s *QuestionRows) Validate(_ context.Context, _ *sql.Tx, _ recordcommits.Commit, _ recordcommits.Owed, requests []recordrelations.WriteRequest) error {
	for _, r := range requests {
		if _, err := decodeQuestion(r); err != nil {
			return err
		}
	}
	return nil
}

// Apply stores the question on the session's active run.
func (s *QuestionRows) Apply(ctx context.Context, tx *sql.Tx, c recordcommits.Commit, requests []recordrelations.WriteRequest) ([]recordcommits.RowResult, error) {
	out := make([]recordcommits.RowResult, len(requests))
	for i, r := range requests {
		q, err := decodeQuestion(r)
		if err != nil {
			return nil, err
		}
		id, _ := r.ID.(string)
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("question %d has no ID", r.Position)
		}
		run, err := s.Asks.Vars.StampActiveTx(ctx, tx, c.SessionID, openQuestion(id, q))
		if err == nil && run == nil {
			err = askUserReject(policycode.AskUserNoActiveRun, nil)
		}
		if err != nil {
			return nil, questionRefusal(r, err)
		}
		facts, err := json.Marshal(run)
		if err != nil {
			return nil, err
		}
		out[i] = recordcommits.RowResult{RowID: id, Changed: true, Outcome: questionAsked, Facts: facts}
	}
	return out, nil
}

// Committed shows the question to whoever watches the session.
func (s *QuestionRows) Committed(ctx context.Context, c recordcommits.Commit, rows []recordcommits.RowResult) {
	if s.Deliver != nil {
		s.Deliver()
	}
	for _, row := range rows {
		var run api.WorkflowRun
		if json.Unmarshal(row.Facts, &run) == nil {
			s.Asks.questionOpened(ctx, c.SessionID, row.RowID, &run)
		}
	}
}

func decodeQuestion(r recordrelations.WriteRequest) (preparedQuestion, error) {
	var q preparedQuestion
	if r.Op != recordrelations.RequestInsert {
		return q, fmt.Errorf("questions do not take %s", r.Op)
	}
	if err := json.Unmarshal(r.Prepared, &q); err != nil {
		return q, fmt.Errorf("%w: question %d: %w", recordcommits.ErrPreparedUnreadable, r.Position, err)
	}
	return q, nil
}
