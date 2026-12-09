package promptloop_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type portableFixture struct {
	sequentialLLMClient
	planStop, tool, tier string
	batch                []api.ToolCall
}

func (c *portableFixture) Stream(_ context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.requests = append(c.requests, req)
	chunk := modelcall.StreamChunk{ProviderID: "fixture", Model: "test-model", Done: true, FinishReason: "eos"}
	switch len(c.requests) {
	case 1:
		chunk.FinishReason = "max_tokens"
		chunk.Err = &failure.ProviderOutputTruncatedError{ProviderID: chunk.ProviderID, Model: chunk.Model, FinishReason: "max_tokens", MaxTokens: 4096, CompletionTokens: 4096, ToolName: c.tool, NoAutomaticRetry: true, NoCallsReleased: true, ToolCallTruncated: true, ModelTier: c.tier, Artifact: "fixture-identity"}
	case 2:
		chunk.Content = "Operation: [sample.txt] Write the requested result into sample.txt.\nCheck: Read sample.txt and compare its content."
		chunk.FinishReason = c.planStop
	case 3:
		chunk.ToolCalls = c.batch
	default:
		chunk.Content = "The small step is complete."
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- chunk
	close(ch)
	return ch, nil
}

func TestPortableRecoveryExecution(t *testing.T) {
	for _, tc := range []struct {
		name, tool, planStop, tier string
		count, requests, executed  int
	}{
		{"command", "command", "eos", "stock_gemma4_12b", 1, 4, 1},
		{"inline code", "python", "eos", "stock_gemma4_12b", 1, 4, 1},
		{"script", "python", "eos", "stock_gemma4_12b", 1, 4, 1},
		{"module", "python", "eos", "stock_gemma4_12b", 1, 4, 1},
		{"clipped planner", "command", "length", "stock_gemma4_12b", 1, 2, 0},
		{"multiple actions", "python", "eos", "stock_gemma4_12b", 2, 3, 0},
		{"unknown tier", "command", "eos", "other", 1, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := storetest.New(t, testdbseed.DefaultProjectID)
			sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create session", err)
			turn, err := st.Turns.BeginTurn(ctx, store.TurnStart{ProjectID: sess.ProjectID, SessionID: sess.ID, Origin: store.TurnOriginUser, InputJSON: "{}"})
			testutil.FailErr(t, "begin turn", err)
			client := &portableFixture{tool: tc.tool, planStop: tc.planStop, tier: tc.tier}
			args := map[string]any{"command": "printf done"}
			switch tc.name {
			case "inline code":
				args = map[string]any{"code": "print(42)"}
			case "script":
				args = map[string]any{"script": "check.py"}
			case "module":
				args = map[string]any{"module": "unittest"}
			}
			for i := 0; i < tc.count; i++ {
				client.batch = append(client.batch, api.ToolCall{ID: []string{"one", "two"}[i], Name: tc.tool, Args: args})
			}
			executions := 0
			registry := toolstest.NewRegistry()
			testutil.FailErr(t, "register executor", registry.Register(tc.tool, func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				executions++
				return "done", nil
			}))
			testutil.FailErr(t, "register ordinary progress tool", registry.Register("update_progress", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
				t.Fatal("non-portable recovery tool executed")
				return "", nil
			}))
			deps := promptloop.StoreDeps(st)
			deps.Model.LLM = client
			deps.Context.Tools = registry
			deps.Projection.LinkPortableReplacement = st.Turns.LinkPortableReplacement
			deps.Projection.ClaimPortableRecovery = st.Turns.ClaimPortableRecovery
			deps.Closeout.EvaluateContentAnchor = func(_ context.Context, _ *api.Session, _ string, obs oar.ContentObservation, _ string, _ map[string]any) (*guidance.Refusal, bool) {
				r := obs.PortableRecovery
				if r == nil || r.ModelTier != "stock_gemma4_12b" {
					return nil, false
				}
				return guidance.NewRefusal(map[string]policycode.Code{"plan": policycode.PortableRecoveryPlan, "act": policycode.PortableRecoveryAct}[r.Stage], "Recovery instruction from rule"), true
			}
			result, err := promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{Session: sess, SessionID: sess.ID, TurnID: turn.Turn.ID, AttemptID: turn.Attempt.ID, ProfileID: "coordinator", History: userHistory("Write the requested result into sample.txt.")})
			testutil.FailErr(t, "run", err)
			if len(client.requests) != tc.requests || executions != tc.executed {
				t.Fatalf("provider calls=%d executor calls=%d, want %d/%d; outcome=%+v", len(client.requests), executions, tc.requests, tc.executed, result.OutputTruncated)
			}
			if len(client.requests) >= 2 {
				r := client.requests[1]
				if r.ToolsCallable() || len(r.Tools) != 0 || r.MaxTokens != 64 || r.ToolUse != modelcall.ToolUseForbidden {
					t.Fatal("planner request not tool-free and bounded")
				}
			}
			if len(client.requests) >= 3 {
				r := client.requests[2]
				if !r.ToolsCallable() || r.MaxTokens != 1536 || len(r.Tools) != 1 || r.Tools[0].Name != tc.tool {
					t.Fatal("action request not callable and bounded")
				}
				found := false
				for _, m := range r.Messages {
					if strings.HasPrefix(m.Content, "Operation:") {
						found = m.Role == api.MessageRoleAssistant && m.Origin == api.MessageOriginModel && m.Authority == api.ContentAuthorityNone
					}
				}
				if !found {
					t.Fatal("missing model-origin plan")
				}
			}
			if tc.executed == 1 {
				link := result.PortableReplacement
				if link == nil || link.OriginalCallID == "" || link.Plan.CallID == "" || link.Action.CallID == "" || link.Plan.FinishReason != "eos" || link.Action.FinishReason != "eos" || link.ToolCallID != "one" {
					t.Fatalf("missing settled replacement call identities: %+v", link)
				}
			}
			if tc.planStop == "length" && (result.OutputTruncated == nil || result.OutputTruncated.RecoveryPlan == nil || result.OutputTruncated.RecoveryPlan.FinishReason != "length") {
				t.Fatalf("lost actual planner stop: %+v", result.OutputTruncated)
			}
		})
	}
}

func TestParsedCallOnServiceLengthStopCannotDispatch(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "session", err)
	seq := &sequentialLLMClient{completions: []*modelcall.Completion{{ToolCalls: []api.ToolCall{{ID: "parsed", Name: "command", Args: map[string]any{"command": "cat << '"}}}, FinishReason: "length"}}}
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register recorder", reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		t.Fatal("unterminated call dispatched")
		return "", nil
	}))
	deps := promptloop.StoreDeps(st)
	deps.Model.LLM = seq
	deps.Context.Tools = reg
	result, err := promptloop.NewPromptLoopForTest(deps).Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, ProfileID: "coordinator", History: userHistory("Write the sample.")})
	testutil.FailErr(t, "settle service length stop", err)
	if len(seq.requests) != 1 || result.OutputTruncated == nil || !result.OutputTruncated.NoAutomaticRetry || result.OutputTruncated.ToolCallTruncated {
		t.Fatalf("unexpected service settlement: %+v", result.OutputTruncated)
	}
}
