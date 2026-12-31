package promptloop_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLoopProseFinishInputOmitsToolsOnFirstTurn(t *testing.T) {
	readCalls := 0
	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{ToolCalls: []api.ToolCall{{ID: "tc1", Name: "read", Args: map[string]any{"path": "x.go"}}},
			Content: `{"leg_status":"complete","brief":"done"}`},
	}}
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	ctx := context.Background()
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.ParentSessionID = "parent-1"
	sess.AgentType = orchestration.ProfileImplementer
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register read", reg.Register("read", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		readCalls++
		return "ok", nil
	}))
	deps := promptloop.StoreDeps(sessionStore)
	deps.Model.LLM = client
	deps.Context.Policy = &fixedToolPolicy{metas: []tools.ToolMeta{{Name: "read"}}}
	deps.Context.Tools = reg
	loop := promptloop.NewPromptLoopForTest(deps)
	result, err := loop.Run(ctx, promptloop.PromptRunInput{
		SessionID:   sess.ID,
		Session:     sess,
		History:     userHistory("closeout"),
		ProfileID:   "implementer",
		ProseFinish: true,
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID,
				Agent: "implementer"},
		},
	})
	testutil.FailErr(t, "loop.Run failed", err)
	if len(client.requests) != 1 || len(client.requests[0].Tools) != 1 || client.requests[0].Tools[0].Name != "complete_leg" {
		t.Fatalf("request tools = %+v, want exactly [complete_leg]", client.requests)
	}
	if readCalls != 0 {
		t.Fatalf("prose-finish turn executed %d read calls", readCalls)
	}
	if !strings.Contains(result.LastAssistantContent, `"leg_status"`) {
		t.Fatalf("content = %q want closeout JSON", result.LastAssistantContent)
	}
}

func TestLoopRespectsMaxIterations(t *testing.T) {
	client := llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: ".*",
		ToolCalls: []llm.MockToolCall{{
			ID:   "tc1",
			Name: "read",
			Args: map[string]any{"path": "x"},
		}},
	}}})
	store := storetest.New(t, testdbseed.DefaultProjectID)
	limits := settings.DefaultSessionLimits()
	limits.MaxIterations = 2
	deps := promptloop.StoreDeps(store)
	deps.Context.Limits = func(context.Context, *api.Session) (settings.SessionLimits, error) {
		return limits, nil
	}
	deps.Model.LLM = client
	deps.Context.Tools = toolstest.NewRegistry()
	deps.Context.Policy = &recordingToolPolicy{}
	loop := promptloop.NewPromptLoopForTest(deps)
	ctx := context.Background()
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{SessionID: sess.ID, Session: sess, History: userHistory("go"), ProfileID: "explore_readonly", ToolCtx: tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID},
	}})
	testutil.FailErr(t, "loop.Run failed", err)
	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	var assistants int
	for _, msg := range msgs {
		if msg.Role == api.MessageRoleAssistant {
			assistants++
		}
	}
	if assistants != limits.MaxIterations {
		t.Fatalf("assistant messages = %d want %d (one draft slot per model turn; a committed step keeps its row)", assistants, limits.MaxIterations)
	}
}

type recordingProseClient struct {
	repeatedProseClient
	sent [][]api.Message
}

func (c *recordingProseClient) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	c.sent = append(c.sent, slices.Clone(req.Messages))
	return c.repeatedProseClient.Stream(ctx, req)
}

func sentRows(messages []api.Message) []string {
	rows := make([]string, len(messages))
	for i, msg := range messages {
		rows[i] = fmt.Sprintf("%s %s %q", msg.Role, msg.ID, msg.Content)
	}
	return rows
}

// Whatever reaches the model while a reply is being replaced, each request
// starts with the rows of the one before, and so does the chat as stored.
func TestStoredChatKeepsTheOrderThatRequestsCarried(t *testing.T) {
	arrivals := []string{"nothing", "notice", "decision", "policy feedback", "phase guidance", "user message"}
	for _, arrival := range arrivals {
		for rejections := 1; rejections <= 2; rejections++ {
			for before := 2; before <= rejections+1; before++ {
				t.Run(fmt.Sprintf("%s/rejections=%d/before request %d", arrival, rejections, before), func(t *testing.T) {
					checkSentOrder(t, arrival, rejections, before)
				})
			}
		}
	}
}

func checkSentOrder(t *testing.T, arrival string, rejections, before int) {
	t.Helper()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	history := []api.Message{{ID: uuid.NewString(), Role: api.MessageRoleUser, Content: "Make the edit"}}
	testutil.FailErr(t, "store request", repos.Transcript.AppendMessages(t.Context(), sess.ID, history...))

	client := &recordingProseClient{}
	arrived := false
	due := func(kind string) bool {
		if kind != arrival || arrived || len(client.sent) != before-1 {
			return false
		}
		arrived = true
		return true
	}
	take := func(kind string, row api.Message) func(context.Context, string) ([]api.Message, error) {
		return func(ctx context.Context, sessionID string) ([]api.Message, error) {
			if !due(kind) {
				return nil, nil
			}
			row.ID = uuid.NewString()
			rows := []api.Message{row}
			err := repos.Transcript.AppendMessages(ctx, sessionID, rows...)
			return rows, err
		}
	}
	hostRow := api.Message{
		Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem,
		TrustTier: api.ContentTrustTierTrusted, Visibility: api.MessageVisibilityInternal, Content: arrival,
	}
	decision, feedback := hostRow, hostRow
	decision.Kind, decision.Authority = api.MessageKindPersonDecision, api.ContentAuthorityNone
	feedback.Kind, feedback.HostSignalID = api.MessageKindCoordinatorGuidance, api.HostSignalPolicyFeedback

	deps := promptloop.StoreDeps(repos)
	deps.Model.LLM = client
	deps.Context.Tools = toolstest.NewRegistry()
	deps.Context.Policy = &recordingToolPolicy{}
	deps.Context.BuildMessages = func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
		return api.FilterProviderPromptHistory(history), nil
	}
	deps.Inbox = promptloop.InboxDeps{
		TakeDecisions:      take("decision", decision),
		TakePolicyFeedback: take("policy feedback", feedback),
		TakePhaseGuidance:  take("phase guidance", hostRow),
		TakeUserSend:       take("user message", api.Message{Role: api.MessageRoleUser, Content: arrival}),
	}
	deps.Nudges.CheckSpendCeiling = func(context.Context, string, *api.Session) (promptloop.SpendCeilingCheck, error) {
		return promptloop.SpendCeilingCheck{Runway: promptloop.SpendRunway{Low: due("notice")}}, nil
	}
	deps.Nudges.SpendRunwayNudge = func(context.Context, *api.Session, prompts.Reader, float64) promptloop.HostNudge {
		return promptloop.HostNudge{Content: arrival, SignalID: "spend-runway"}
	}
	deps.Closeout.BeforeFinishNoToolTurn = func(_ context.Context, _ *api.Session, _ []api.Message, _ string, _ guidance.CloseoutDraft, _ string, _ bool, _ []string, _ bool) (*guidance.Refusal, bool) {
		if len(client.sent) > rejections {
			return nil, false
		}
		return guidance.NewRefusal(policycode.SourceEvidenceUnmetBeforeCloseout, fmt.Sprintf("Refusal %d", len(client.sent))), true
	}

	_, err = promptloop.NewPromptLoopForTest(deps).Run(t.Context(), promptloop.PromptRunInput{
		SessionID: sess.ID, Session: sess, History: history, ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID}},
	})
	testutil.FailErr(t, "run", err)
	if len(client.sent) <= rejections || arrived != (arrival != "nothing") {
		t.Fatalf("requests = %d, arrived = %v", len(client.sent), arrived)
	}
	stored, err := repos.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "reload chat", err)
	views := append(slices.Clone(client.sent), api.FilterProviderPromptHistory(stored))
	for i := 1; i < len(views); i++ {
		earlier, later := sentRows(views[i-1]), sentRows(views[i])
		if len(later) < len(earlier) || !slices.Equal(later[:len(earlier)], earlier) {
			t.Fatalf("view %d does not start with view %d:\n%q\n%q", i, i-1, later, earlier)
		}
	}
}
