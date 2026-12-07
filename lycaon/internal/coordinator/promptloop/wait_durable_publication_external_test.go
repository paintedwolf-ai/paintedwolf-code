package promptloop_test

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// TestLoopReloadRetainsPublishedMidTurnNoteForWaitGuard verifies BR08/I9 at the
// loop level: a note published on iteration n survives the between-iteration
// history reload and is visible to BeforeToolRun on iteration n+1, so wait is
// not refused with WAIT_HIDDEN_TEXT.
func TestLoopReloadRetainsPublishedMidTurnNoteForWaitGuard(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	userMsg := api.Message{
		ID:        "u-1",
		Role:      api.MessageRoleUser,
		Origin:    api.MessageOriginUser,
		Content:   "build it",
		CreatedAt: time.Now().UTC(),
	}
	testutil.FailErr(t, "append user message", st.Transcript.AppendMessages(ctx, sess.ID, userMsg))

	reg := tools.NewDefaultRegistry()
	dispatched := 0
	testutil.FailErr(t, "register task", reg.Register("task", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		dispatched++
		tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: "job-1"}
		return `{"job_id":"job-1","status":"enqueued"}`, nil
	}))
	waitRuns := 0
	testutil.FailErr(t, "register wait", reg.Register("wait", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		waitRuns++
		tctx.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
		return `{"status":"sleeping"}`, nil
	}))

	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{
			Content:   "Dispatching a worker to build the app.",
			ToolCalls: []api.ToolCall{{ID: "tc-task", Name: "task", Args: taskCallArgs("implementer", "build the app")}},
		},
		{
			ToolCalls: []api.ToolCall{{ID: "tc-wait", Name: "wait", Args: map[string]any{"conditions": []any{map[string]any{"kind": "next_worker_done"}}}}},
		},
		{
			Content: "Done.",
		},
	}}

	var (
		waitBeforeToolCalled bool
		waitHistory          []api.Message
		waitVisibility       guard.WaitVisibility
		waitRefusedByOAR     bool
		reloadedHistories    int
	)

	deps := promptloop.StoreDeps(st)
	deps.Context.LoadedTools = func(string) map[string]bool {
		return map[string]bool{"task": true, "wait": true}
	}
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.ImplementSessionState = func(context.Context, *api.Session) surface.ImplementSessionState {
		return surface.ImplementSessionState{WorkersInFlight: dispatched}
	}
	deps.Tools.ReloadHistory = func(ctx context.Context, sessionID string, sess *api.Session, surfaceID string) ([]api.Message, error) {
		reloadedHistories++
		stored, err := st.Transcript.GetMessages(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		assembled, _ := promptassembly.Assemble(sess, stored, promptassembly.Config{
			SurfaceID:        surfaceID,
			CompactionConfig: compaction.DefaultCompactionConfig(),
		})
		return assembled, nil
	}
	deps.Tools.BeforeToolRun = func(_ context.Context, sess *api.Session, history []api.Message, tool string, _ map[string]any) (string, bool, error) {
		if tool != "wait" {
			return "", false, nil
		}
		waitBeforeToolCalled = true
		waitHistory = append([]api.Message(nil), history...)
		waitVisibility = guard.DeriveWaitVisibility(history)
		gc := oar.NewGuardContext()
		guard.ObserveWaitVisibility(sess, history, tool, true, gc)
		if oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, guard.WaitHiddenTextCode) {
			waitRefusedByOAR = true
			return "", false, guidance.NewRefusal(guard.WaitHiddenTextCode, "unpublished draft")
		}
		return "", false, nil
	}

	loop := promptloop.NewPromptLoopForTest(deps)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   []api.Message{userMsg},
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"},
		},
	})
	testutil.FailErr(t, "loop.Run", err)

	stored, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get stored messages", err)

	var carrierID, noteID string
	for _, msg := range stored {
		if msg.Role == api.MessageRoleAssistant && len(msg.ToolCalls) > 0 && msg.ToolCalls[0].Name == "task" {
			carrierID = msg.ID
		}
		if api.IsAgentNoteMessage(msg) {
			noteID = msg.ID
		}
	}
	if carrierID == "" || noteID == "" || noteID != api.MidTurnNoteID(carrierID) {
		t.Fatalf("expected published derived note in store: carrierID=%q noteID=%q want=%q", carrierID, noteID, api.MidTurnNoteID(carrierID))
	}
	if reloadedHistories == 0 {
		t.Fatal("expected ReloadHistory to run between iterations")
	}
	if !waitBeforeToolCalled {
		for i, m := range stored {
			t.Logf("stored[%d] id=%s role=%s kind=%s content=%q toolCalls=%d toolResult=%+v", i, m.ID, m.Role, m.Kind, m.Content, len(m.ToolCalls), m.ToolResult)
		}
		t.Fatal("expected BeforeToolRun to be called for wait on iteration n+1")
	}

	hasNoteInBeforeToolRun := false
	for _, msg := range waitHistory {
		if msg.ID == noteID && api.IsAgentNoteMessage(msg) {
			hasNoteInBeforeToolRun = true
			break
		}
	}
	storedVis := guard.DeriveWaitVisibility(stored)
	t.Logf("stored_note=%s reloaded=%d before_tool_has_note=%v wait_visibility=%+v stored_visibility=%+v refused=%v wait_runs=%d",
		noteID, reloadedHistories, hasNoteInBeforeToolRun, waitVisibility, storedVis, waitRefusedByOAR, waitRuns)

	if !hasNoteInBeforeToolRun {
		t.Fatalf("history handed to BeforeToolRun on iteration n+1 lacks published note %s (reloaded=%d, waitVisibility=%+v, refused=%v)",
			noteID, reloadedHistories, waitVisibility, waitRefusedByOAR)
	}
	if waitVisibility.Pending() {
		t.Fatalf("DeriveWaitVisibility on BeforeToolRun history reported Pending=true: %+v", waitVisibility)
	}
	if waitRefusedByOAR || waitRuns != 1 {
		t.Fatalf("wait was refused=%v waitRuns=%d, want refused=false waitRuns=1", waitRefusedByOAR, waitRuns)
	}
}

// TestLoopReloadRefusesWaitAfterWithheldUpdate confirms that a wait after an
// update that was withheld (never published as a note) is still refused with
// WAIT_HIDDEN_TEXT after history reload.
func TestLoopReloadRefusesWaitAfterWithheldUpdate(t *testing.T) {
	ctx := context.Background()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	userMsg := api.Message{
		ID:        "u-withheld",
		Role:      api.MessageRoleUser,
		Origin:    api.MessageOriginUser,
		Content:   "build it",
		CreatedAt: time.Now().UTC(),
	}
	testutil.FailErr(t, "append user message", st.Transcript.AppendMessages(ctx, sess.ID, userMsg))

	reg := tools.NewDefaultRegistry()
	dispatched := 0
	testutil.FailErr(t, "register task", reg.Register("task", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		dispatched++
		tctx.Effects.Out.Dispatch = &api.WorkerDispatch{WorkerID: "job-1"}
		return `{"job_id":"job-1","status":"enqueued"}`, nil
	}))
	waitRuns := 0
	testutil.FailErr(t, "register wait", reg.Register("wait", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
		waitRuns++
		tctx.Effects.Out.Completion = &api.ToolCompletion{Operation: "wait", State: "parked", ResourceKind: "wait"}
		return `{"status":"sleeping"}`, nil
	}))

	client := &sequentialLLMClient{completions: []*modelcall.Completion{
		{
			// Invalid citation forces mid-turn publication to withhold this update.
			Content:   "Found the issue in [read#999], dispatching worker.",
			ToolCalls: []api.ToolCall{{ID: "tc-task", Name: "task", Args: taskCallArgs("implementer", "fix it")}},
		},
		{
			ToolCalls: []api.ToolCall{{ID: "tc-wait", Name: "wait", Args: map[string]any{"conditions": []any{map[string]any{"kind": "next_worker_done"}}}}},
		},
		{
			Content: "Done.",
		},
	}}

	var (
		waitBeforeToolCalled bool
		waitRefusedByOAR     bool
	)

	deps := promptloop.StoreDeps(st)
	deps.Context.LoadedTools = func(string) map[string]bool {
		return map[string]bool{"task": true, "wait": true}
	}
	deps.Model.LLM = client
	deps.Context.Tools = reg
	deps.Context.ImplementSessionState = func(context.Context, *api.Session) surface.ImplementSessionState {
		return surface.ImplementSessionState{WorkersInFlight: dispatched}
	}
	deps.Tools.ReloadHistory = func(ctx context.Context, sessionID string, sess *api.Session, surfaceID string) ([]api.Message, error) {
		stored, err := st.Transcript.GetMessages(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		assembled, _ := promptassembly.Assemble(sess, stored, promptassembly.Config{
			SurfaceID:        surfaceID,
			CompactionConfig: compaction.DefaultCompactionConfig(),
		})
		return assembled, nil
	}
	deps.Tools.BeforeToolRun = func(_ context.Context, sess *api.Session, history []api.Message, tool string, _ map[string]any) (string, bool, error) {
		if tool != "wait" {
			return "", false, nil
		}
		waitBeforeToolCalled = true
		gc := oar.NewGuardContext()
		guard.ObserveWaitVisibility(sess, history, tool, true, gc)
		if oartest.EvaluateHasCode(t, gc, oar.AnchorCoordinatorPreInvoke, guard.WaitHiddenTextCode) {
			waitRefusedByOAR = true
			return "", false, guidance.NewRefusal(guard.WaitHiddenTextCode, "unpublished draft")
		}
		return "", false, nil
	}

	loop := promptloop.NewPromptLoopForTest(deps)
	_, err = loop.Run(ctx, promptloop.PromptRunInput{
		SessionID: sess.ID,
		Session:   sess,
		History:   []api.Message{userMsg},
		ProfileID: "coordinator",
		ToolCtx: tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: sess.ID, Agent: "coordinator"},
		},
	})
	testutil.FailErr(t, "loop.Run", err)

	stored, err := st.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get stored messages", err)
	for _, msg := range stored {
		if api.IsAgentNoteMessage(msg) {
			t.Fatalf("withheld update must not publish a note: %+v", msg)
		}
	}
	if !waitBeforeToolCalled {
		t.Fatal("expected BeforeToolRun to be called for wait")
	}
	if !waitRefusedByOAR || waitRuns != 0 {
		t.Fatalf("wait after withheld update: refused=%v waitRuns=%d, want refused=true waitRuns=0", waitRefusedByOAR, waitRuns)
	}
}
