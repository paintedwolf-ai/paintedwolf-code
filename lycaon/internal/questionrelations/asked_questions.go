package questionrelations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
)

// The states of a question to the coordinator or to a person.
const (
	questionWaiting   = "waiting"
	questionAnswered  = "answered"
	questionWithdrawn = "withdrawn"
)

// ReadDecisionRequests computes decision_requests rows inside rc.Tx: what the
// workers of a coordinator asked, or what a worker asked itself.
func ReadDecisionRequests(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.DecisionRequestsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	if !rc.Reach.AllowedKind(recordrelations.CoordinationKind) {
		return nil, nil
	}
	decisions, err := questionledgers.ListDecisionsTx(ctx, rc.Tx, rc.sessionID(), rc.isWorker(), stringFilter(req, "request_id"))
	if err != nil {
		return nil, err
	}
	out := make([]recordrelations.DecisionRequestsRow, 0, len(decisions))
	for _, d := range decisions {
		state, err := decisionState(d)
		if err != nil {
			return nil, err
		}
		row := recordrelations.DecisionRequestsRow{
			RequestId: d.DecisionID, WorkerId: optString(d.WorkerID), Worker: optString(d.Worker), Question: d.Question,
			BlockerClass: optString(d.BlockerClass), RetryOf: optString(d.RetryOf),
			State: &state, CreatedAt: optString(d.AskedAt), AnsweredAt: optString(d.AnsweredAt),
		}
		if d.Round > 0 {
			row.Round = &d.Round
		}
		options, err := storedTexts(d.OptionsJSON)
		if err != nil {
			return nil, fmt.Errorf("decision %s options: %w", d.DecisionID, err)
		}
		if row.Options, err = jsonTexts(options); err != nil {
			return nil, err
		}
		images, err := storedTexts(d.ArtifactIDsJSON)
		if err != nil {
			return nil, fmt.Errorf("decision %s artifacts: %w", d.DecisionID, err)
		}
		if row.Artifacts, err = jsonTexts(images); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

func decisionState(d questionledgers.DecisionRecord) (string, error) {
	switch d.LatestState {
	case questionledgers.DecisionAnswered:
		return questionAnswered, nil
	case questionledgers.DecisionCleared:
		return questionWithdrawn, nil
	case questionledgers.DecisionOpened:
		return questionWaiting, nil
	}
	return "", fmt.Errorf("decision %s has unknown transition %q", d.DecisionID, d.LatestState)
}

// ReadUserQuestions computes user_questions rows inside rc.Tx: what this chat's
// agent asked the person, oldest first. A withdrawn question is there until the
// next one is asked.
func ReadUserQuestions(ctx context.Context, rc ReaderContext, req recordrelations.Request) ([]recordrelations.UserQuestionsRow, error) {
	if rc.Tx == nil {
		return nil, errors.New("questionrelations: read transaction required")
	}
	rows, err := rc.Tx.QueryContext(ctx, `SELECT id, vars_json FROM workflow_runs WHERE session_id = ?`, rc.sessionID())
	if err != nil {
		return nil, fmt.Errorf("list questions: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var asks []runstate.CoordinatorAsk
	for rows.Next() {
		var run, raw string
		if err := rows.Scan(&run, &raw); err != nil {
			return nil, err
		}
		if raw == "" {
			continue
		}
		var vars map[string]any
		if err := json.Unmarshal([]byte(raw), &vars); err != nil {
			return nil, fmt.Errorf("questions of workflow run %s: %w", run, err)
		}
		asks = append(asks, runstate.AnsweredAsks(vars)...)
		if last, ok := runstate.CoordinatorAskFromVars(vars); ok && last.State != runstate.CoordinatorAskAnswered {
			asks = append(asks, last)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.SortStableFunc(asks, func(a, b runstate.CoordinatorAsk) int { return a.CreatedAt.Compare(b.CreatedAt) })
	id := stringFilter(req, "question_id")
	out := make([]recordrelations.UserQuestionsRow, 0, len(asks))
	for _, ask := range asks {
		// A question without a call is the workflow's own.
		if ask.ToolCallID == "" || id != "" && id != ask.ID {
			continue
		}
		row, err := userQuestionRow(ask)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, nil
}

func userQuestionRow(ask runstate.CoordinatorAsk) (recordrelations.UserQuestionsRow, error) {
	row := recordrelations.UserQuestionsRow{
		QuestionId: ask.ID, Question: ask.Prompt, ResponseType: optString(ask.ResponseType),
		State: optString(askState(ask.State)), Answer: optString(ask.Response), SecretVariable: optString(ask.SecretVariable),
		CreatedAt: optString(storedTime(&ask.CreatedAt)), AnsweredAt: optString(storedTime(ask.AnsweredAt)),
	}
	switch ask.Purpose {
	case "clarify", "review", "compare":
		row.Purpose = &ask.Purpose
	}
	var err error
	if row.Options, err = jsonTexts(ask.Options); err != nil {
		return row, err
	}
	images := ask.ArtifactIDs
	if ask.ArtifactID != "" {
		images = []string{ask.ArtifactID}
	}
	if row.Artifacts, err = jsonTexts(images); err != nil {
		return row, err
	}
	if secret := ask.Secret; secret != nil {
		raw, err := json.Marshal(map[string]any{
			"name": secret.Name, "variable": secret.Variable, "purpose": secret.Purpose, "scope": secret.Scope, "agent_use_ttl_seconds": secret.AgentUseTTLSeconds,
		})
		if err != nil {
			return row, err
		}
		row.Secret = optString(string(raw))
	}
	return row, nil
}

func askState(state runstate.CoordinatorAskState) string {
	switch state {
	case runstate.CoordinatorAskPending:
		return questionWaiting
	case runstate.CoordinatorAskAnswered:
		return questionAnswered
	case runstate.CoordinatorAskCanceled, runstate.CoordinatorAskSuperseded:
	}
	return questionWithdrawn
}

func storedTime(at *time.Time) string {
	if at == nil || at.IsZero() {
		return ""
	}
	return timelayout.Format(at.UTC())
}

func storedTexts(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	var texts []string
	err := json.Unmarshal([]byte(raw), &texts)
	return texts, err
}

func jsonTexts(texts []string) (*string, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	raw, err := json.Marshal(texts)
	return optString(string(raw)), err
}
