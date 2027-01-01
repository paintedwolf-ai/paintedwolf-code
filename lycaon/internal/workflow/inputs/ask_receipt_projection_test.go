package inputs

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAnOpenQuestionIsProjectedWhole(t *testing.T) {
	ask := runstate.CoordinatorAsk{ID: "ask", RunID: "run", State: runstate.CoordinatorAskPending, ToolCallID: "operation", Prompt: "Review retained evidence", ResponseType: api.FeedbackResponseSingleChoice, Options: []string{"Approve", "Reject"}, ArtifactIDs: []string{"first", "second"}, IssuedRevision: 3}
	vars := runstate.SetCoordinatorAsk(nil, ask)
	id, prompt, pending := pendingCoordinatorAskFromVars(vars)
	if !pending || id != "ask" || prompt.Prompt != ask.Prompt || len(prompt.ArtifactIDs) != 2 {
		t.Fatalf("pending projection=%+v id=%s", prompt, id)
	}
	prompt.Options[0] = "mutated"
	prompt.ArtifactIDs[0] = "mutated"
	_, again, _ := pendingCoordinatorAskFromVars(vars)
	if again.Options[0] != "Approve" || again.ArtifactIDs[0] != "first" {
		t.Fatalf("projection mutated receipt=%+v", again)
	}
	for _, v := range []map[string]any{
		{"user_feedback": map[string]any{"phase": map[string]any{"pending": true}}},
		{"user_decision": map[string]any{"ignore": "invalid", "phase": map[string]any{"pending": true}}},
	} {
		data := pendingAskRejectData(v)
		if data["phase_id"] != "phase" || data["pending_input_id"] != "phase" {
			t.Fatalf("pending refusal context=%v", data)
		}
	}
	if pendingAskRejectData(nil) != nil {
		t.Fatal("absent pending input synthesized refusal context")
	}
}

type scaffoldFixture struct {
	runstate.ScaffoldRepository
	vars map[string]any
}

func (s *scaffoldFixture) GetVars(context.Context, string) (map[string]any, error) {
	return s.vars, nil
}
func (s *scaffoldFixture) UpsertVars(_ context.Context, _ string, vars map[string]any) error {
	s.vars = vars
	return nil
}
func TestDeferredBlueprintLaunchIsConsumedOnceWithoutLosingScaffold(t *testing.T) {
	store := &scaffoldFixture{vars: map[string]any{"retained": "fact"}}
	service := &Scaffold{Store: store}
	if err := service.Store.UpsertVars(t.Context(), "session", runstate.SetWorkflowStartProposal(store.vars, "catalog", "1.0.0", "")); err != nil {
		t.Fatalf("record start proposal: %v", err)
	}
	if err := service.SetPendingBlueprintLaunchPath(t.Context(), "session", "plans/launch.md"); err != nil {
		t.Fatalf("record deferred path: %v", err)
	}
	if path, err := service.TakePendingBlueprintLaunchPath(t.Context(), "session"); err != nil || path != "plans/launch.md" {
		t.Fatalf("deferred path=%q err=%v", path, err)
	}
	if path, err := service.TakePendingBlueprintLaunchPath(t.Context(), "session"); err != nil || path != "" {
		t.Fatalf("deferred path replay=%q err=%v", path, err)
	}
	service.ClearStartState(t.Context(), "session")
	if store.vars["retained"] != "fact" {
		t.Fatalf("scaffold clearing lost unrelated fact=%v", store.vars)
	}
}

// secretRow is a question for a secret as the agent writes it.
func secretRow(secret string) recordrelations.WriteRequest {
	return recordrelations.WriteRequest{Relation: recordrelations.UserQuestions, Op: recordrelations.RequestInsert,
		Values: map[string]any{"question": " Provide key ", "response_type": "secret", "secret": secret}}
}

func TestASecretsLifetimeIsReadOrRefused(t *testing.T) {
	req, err := questionRequest(secretRow(`{"name":" Deploy key ","purpose":" release ","scope":"project","agent_use_ttl_seconds":60}`))
	if err != nil || req.Secret == nil || req.Secret.Name != "Deploy key" || req.Secret.Purpose != "release" || req.Secret.Scope != "project" || req.Secret.AgentUseTTLSeconds != 60 {
		t.Fatalf("secret = %+v err = %v", req.Secret, err)
	}
	for _, ttl := range []string{"1.5", "-1", strconv.FormatInt(maxAskSecretAgentUseLifetimeSeconds+1, 10), `"60"`} {
		_, err := questionRequest(secretRow(`{"name":"Key","agent_use_ttl_seconds":` + ttl + `}`))
		refused, ok := errors.AsType[*recordrelations.RequestRefusedError](err)
		if !ok || refused.Code != policycode.AskUserSecretMetadataInvalid || refused.Data["field"] != "secret.agent_use_ttl_seconds" {
			t.Fatalf("lifetime %s: %v", ttl, err)
		}
	}
}
