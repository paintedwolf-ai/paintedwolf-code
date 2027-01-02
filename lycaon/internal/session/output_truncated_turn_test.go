package session

import (
	"context"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testtool"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type outputTruncatedFixtureLLM struct {
	entry       modelinfo.Entry
	maxTokens   int
	completions []*modelcall.Completion
	requests    []modelcall.CompletionRequest
	idx         int
}

func (f *outputTruncatedFixtureLLM) ModelEntry(_ string) (modelinfo.Entry, bool) {
	return f.entry, f.entry.ID != ""
}

func (f *outputTruncatedFixtureLLM) Complete(_ context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	if f.idx >= len(f.completions) {
		return &modelcall.Completion{Content: "unexpected extra call", FinishReason: "stop"}, nil
	}
	out := *f.completions[f.idx]
	f.idx++
	return &out, nil
}

func (f *outputTruncatedFixtureLLM) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	if req.MaxTokens == 0 && f.maxTokens > 0 {
		req.MaxTokens = f.maxTokens
	}
	f.requests = append(f.requests, req)
	completion, err := f.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	ch := make(chan modelcall.StreamChunk, 1)
	ch <- modelcall.StreamChunk{
		Content:             completion.Content,
		ToolCalls:           completion.ToolCalls,
		ToolArgsDiagnostics: completion.ToolArgsDiagnostics,
		FinishReason:        completion.FinishReason,
		ProviderID:          completion.ProviderID,
		Model:               completion.Model,
		Done:                true,
	}
	close(ch)
	return ch, nil
}

func newOutputTruncatedTestHost(t *testing.T, client modelcall.LLMClient) (*Host, *store.Repositories) {
	t.Helper()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	registry := toolstest.NewRegistry()
	_ = registry.Register("write", func(_ context.Context, _ map[string]any, _ tools.ToolContext) (string, error) {
		return "written", nil
	})
	mgr := NewHost(sessionStore, Models{
		Client: client,
		Limits: settings.DefaultSessionLimits(),
	}, registry)
	oartest.InstallCloseoutPolicy(t, mgr)
	mgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: registry})
	mgr.SetDataDir(t.TempDir())
	return mgr, sessionStore
}

func TestCoordinatorTurnRecoversOnceFromLengthTruncatedToolCall(t *testing.T) {
	tc := api.ToolCall{
		ID:            "call_write_trunc",
		Name:          "write",
		ArgsTruncated: true,
	}

	client := &outputTruncatedFixtureLLM{
		entry: modelinfo.Entry{
			ID:                "gpt-4o",
			MaxTokens:         4096,
			ProviderMaxTokens: 16384,
		},
		maxTokens: 4096,
		completions: []*modelcall.Completion{
			{
				ProviderID:   "openai",
				Model:        "gpt-4o",
				FinishReason: "length",
				ToolCalls:    []api.ToolCall{tc},
				ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{
					tc.ID: {RawBytes: 256, ParseOutcome: "truncated"},
				},
			},
			{
				ProviderID:   "openai",
				Model:        "gpt-4o",
				FinishReason: "stop",
				Content:      "Wrote the file in smaller steps.",
			},
		},
	}

	mgr, sessionStore := newOutputTruncatedTestHost(t, client)
	ctx := context.Background()
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	resp, err := mgr.Submissions.Prompt(ctx, sess.ID, "write the large file")
	testutil.FailErr(t, "Prompt must recover on first length truncation", err)
	if resp.Outcome != promptresult.OutcomeCompleted {
		t.Fatalf("resp.Outcome = %q, want %q", resp.Outcome, promptresult.OutcomeCompleted)
	}
	if len(client.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(client.requests))
	}

	head, err := sessionStore.Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "LatestTurnHeadState", err)
	status := head.Status
	if status != store.TurnStatusComplete {
		t.Fatalf("turn status = %q, want %q", status, store.TurnStatusComplete)
	}
}

func TestCoordinatorTurnSecondLengthTruncationRecordsTypedOutcomeWithoutFailedTurn(t *testing.T) {
	tc := api.ToolCall{
		ID:            "call_write_trunc",
		Name:          "write",
		ArgsTruncated: true,
	}

	client := &outputTruncatedFixtureLLM{
		entry: modelinfo.Entry{
			ID:                "claude-sonnet-4-5",
			MaxTokens:         8192,
			ProviderMaxTokens: 64000,
		},
		maxTokens: 8192,
		completions: []*modelcall.Completion{
			{
				ProviderID:   "anthropic",
				Model:        "claude-sonnet-4-5",
				FinishReason: "length",
				ToolCalls:    []api.ToolCall{tc},
				ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{
					tc.ID: {RawBytes: 512, ParseOutcome: "truncated"},
				},
			},
			{
				ProviderID:   "anthropic",
				Model:        "claude-sonnet-4-5",
				FinishReason: "length",
				ToolCalls:    []api.ToolCall{tc},
				ToolArgsDiagnostics: map[string]toolcontract.ToolCallArgsDiagnostic{
					tc.ID: {RawBytes: 512, ParseOutcome: "truncated"},
				},
			},
		},
	}

	mgr, sessionStore := newOutputTruncatedTestHost(t, client)
	ctx := context.Background()
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	resp, err := mgr.Submissions.Prompt(ctx, sess.ID, "write the huge file")
	testutil.FailErr(t, "Prompt must not fail on second length truncation", err)
	if resp == nil {
		t.Fatal("expected non-nil prompt result")
	}
	if resp.Outcome != promptresult.OutcomeOutputTruncated {
		t.Fatalf("resp.Outcome = %q, want %q", resp.Outcome, promptresult.OutcomeOutputTruncated)
	}
	if resp.OutputTruncated == nil {
		t.Fatal("expected resp.OutputTruncated details")
	}
	if !resp.OutputTruncated.ToolCallTruncated || !resp.OutputTruncated.NoCallsReleased || resp.OutputTruncated.ToolName != "write" || resp.OutputTruncated.ToolArgsBytes != 512 {
		t.Fatalf("unexpected tool metadata on resp.OutputTruncated: %+v", resp.OutputTruncated)
	}
	if !resp.OutputTruncated.LowOutputCeiling || resp.OutputTruncated.ConfiguredMaxTokens != 8192 || resp.OutputTruncated.ProviderMaxTokens != 64000 {
		t.Fatalf("unexpected ceiling metadata on resp.OutputTruncated: %+v", resp.OutputTruncated)
	}
	if resp.OutputTruncated.Notice == "" {
		t.Fatal("expected a visible terminal notice")
	}

	head, err := sessionStore.Turns.LatestTurnHeadState(ctx, sess.ID)
	testutil.FailErr(t, "LatestTurnHeadState", err)
	status := head.Status
	if status != store.TurnStatusComplete {
		t.Fatalf("turn status = %q, want %q", status, store.TurnStatusComplete)
	}
}

// A generic phase wake may already be waiting on the dispatch lane when the model cap settles.
func TestSavedNoRetryTurnFencesOnlyItsOwnWorkflowRetry(t *testing.T) {
	ctx := t.Context()
	client := &outputTruncatedFixtureLLM{completions: []*modelcall.Completion{
		{Content: "Original reply.", FinishReason: "stop"}, {Content: "A new reply.", FinishReason: "stop"},
	}}
	mgr, repos := newOutputTruncatedTestHost(t, client)
	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	_, err = mgr.Submissions.Prompt(ctx, sess.ID, "What is my project's mascot?")
	testutil.FailErr(t, "seed actual session history", err)
	const receipt = `{"outcome":"output_truncated","output_truncated":{"finish_reason":"length","max_tokens":16384,"no_automatic_retry":true,"tool_name":"update_progress"}}`
	capTurn := func() store.Turn {
		t.Helper()
		start, err := repos.Turns.BeginTurn(ctx, store.TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: store.TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, repos.DB(), sess.ID, string(store.TurnOriginUser))}})
		testutil.FailErr(t, "begin saved last turn", err)
		last, err := repos.Turns.FinishTurn(ctx, start.Turn.ID, start.Attempt.ID, store.TurnStatusComplete, "", receipt, "")
		testutil.FailErr(t, "finish capped turn", err)
		return last
	}
	last := capTurn()
	runWake := mgr.Coordinator.Loop.Build().RunPrompt
	before := len(client.requests)
	for _, wake := range []loopwake.HostWakeActionableInput{
		{SessionID: sess.ID, Wake: anchor.PhaseAdvanced, RaisedAt: last.CreatedAt},
		{SessionID: sess.ID, Wake: anchor.WaitTimerFired, Inform: anchor.WaitTimerFired, RaisedAt: last.CompletedAt.Add(time.Second)},
	} {
		result, err := runWake(ctx, wake)
		testutil.FailErr(t, "drain workflow wake", err)
		if result != nil || len(client.requests) != before {
			t.Fatalf("wake %q replayed capped session: result=%v calls=%d", wake.Wake, result, len(client.requests)-before)
		}
	}
	raw, _, err := repos.Turns.LatestCompletedTurnOutcome(ctx, sess.ID)
	testutil.FailErr(t, "reload capped head", err)
	if raw != receipt {
		t.Fatalf("unexpected durable head %s", raw)
	}
	other, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create independent session", err)
	_, err = runWake(ctx, loopwake.HostWakeActionableInput{SessionID: other.ID, Wake: anchor.PhaseAdvanced, RaisedAt: last.CreatedAt})
	testutil.FailErr(t, "independent session phase", err)
	if len(client.requests) != before+1 {
		t.Fatalf("other session did not dispatch (%d calls)", len(client.requests)-before)
	}
	_, err = mgr.Submissions.Prompt(ctx, sess.ID, "Please continue.")
	testutil.FailErr(t, "explicit continuation", err)
	if len(client.requests) != before+2 {
		t.Fatalf("user continuation did not dispatch (%d calls)", len(client.requests)-before)
	}

	for _, wake := range []loopwake.HostWakeActionableInput{
		{Wake: anchor.WorkerTaskFinished, CompletingJobID: "finished-child"},
		{Wake: anchor.PhaseAdvanced, Inform: anchor.FeedbackReceived},
		{Wake: anchor.PhaseAdvanced},
	} {
		last := capTurn()
		wake.SessionID = sess.ID
		wake.RaisedAt = last.CreatedAt
		if wake.Wake == anchor.PhaseAdvanced && wake.Inform == "" {
			// A person advancing the workflow after the cap creates new work.
			wake.RaisedAt = last.CompletedAt.Add(time.Millisecond)
		}
		prior := len(client.requests)
		_, err := runWake(ctx, wake)
		testutil.FailErr(t, "dispatch independent wake", err)
		if len(client.requests) != prior+1 {
			t.Fatalf("%s/%s did not dispatch", wake.Wake, wake.Inform)
		}
	}
}
