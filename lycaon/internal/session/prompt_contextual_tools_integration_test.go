//go:build integration

package session_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/vocabulary"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMockLLMReceivesWorkflowFilteredTools(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	specFix := setupContextualToolsFixtureWithLLM(t, api.SessionPostureSpec, rec)
	specManifest := workflowdef.FinalizeManifest(workflowdef.Manifest{
		ID: "spec-tools", Version: "1.0.0", InitialPosture: "spec",
		PhaseDefs: []workflowdef.PhaseDef{{ID: "work", CompleteWhen: vocabulary.CompleteWhenGatesSatisfied, Gates: []string{"research_satisfied"}}},
	})
	specFix.Workflow.Resolver.Overlay = workflowdef.NewRegistry(map[string]workflowdef.Manifest{"spec-tools@1.0.0": specManifest})
	_, err := specFix.Workflow.Starts.StartHuman(t.Context(), specFix.Sess.ID, api.StartWorkflowRunRequest{WorkflowID: specManifest.ID, WorkflowVersion: specManifest.Version})
	testutil.FailErr(t, "start spec workflow", err)
	specFix.Mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	if _, err := specFix.Mgr.Submissions.Prompt(context.Background(), specFix.Sess.ID, "hello"); err != nil {
		testutil.FailErr(t, "specFix.Mgr.Prompt failed", err)
	}
	specSession, err := specFix.Store.Sessions.Get(t.Context(), specFix.Sess.ID)
	testutil.FailErr(t, "read spec workflow posture", err)
	if specSession.Posture != api.SessionPostureSpec || !hasTool(rec.LastRequest().Tools, "command") {
		t.Fatalf("spec workflow lost its reading posture: posture=%s tools=%v", specSession.Posture, toolNames(rec.LastRequest().Tools))
	}
	for _, tool := range rec.LastRequest().Tools {
		if tool.Name == "task" {
			t.Fatalf("spec prompt must not send task: %v", toolNames(rec.LastRequest().Tools))
		}
	}

	buildRec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	buildFix := setupContextualToolsFixtureWithLLM(t, api.SessionPostureSpec, buildRec)
	buildFix.Mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
	buildFix.Mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	if _, err := buildFix.Mgr.Submissions.Prompt(context.Background(), buildFix.Sess.ID, "hello"); err != nil {
		testutil.FailErr(t, "buildFix.Mgr.Prompt failed", err)
	}
	buildSession, err := buildFix.Store.Sessions.Get(t.Context(), buildFix.Sess.ID)
	testutil.FailErr(t, "read attached workflow posture", err)
	if buildSession.Posture != api.SessionPostureBuild {
		t.Fatalf("default workflow posture = %s, want build", buildSession.Posture)
	}
	run, err := buildFix.Workflow.Store.Runs.ActiveBySession(t.Context(), buildFix.Sess.ID)
	testutil.FailErr(t, "read attached workflow", err)
	if run == nil || !runstate.IsAmbientRun(run) {
		t.Fatalf("prompt did not attach its default workflow: %+v", run)
	}
	// An absent selector exposes permitted deferred schemas immediately.
	buildReq := buildRec.LastRequest()
	if !hasTool(buildReq.Tools, "task") || !hasTool(buildReq.Tools, "request_tools") {
		t.Fatalf("build prompt must reach task (ambient implement dispatch primitive): tools=%v", toolNames(buildReq.Tools))
	}
}

func TestMockLLMInvestigateCoordinatorReceivesEndToEndHostContract(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	fix := setupContextualToolsFixtureWithLLM(t, api.SessionPostureBuild, rec)
	investigateEligible := true
	fix.Mgr.SetCoordinatorTurnFrameSource(stubCoordinatorContext{ctx: api.CoordinatorRunContext{
		WorkflowID:                   "implement",
		CurrentPhase:                 "work",
		WorkflowDefaultExecutionMode: surfacecatalog.ExecutionModeInvestigate,
		WorkflowInvestigateEligible:  &investigateEligible,
	}})
	recordRequestedLoad(t, fix.Store, fix.Sess.ID, "command")
	fix.Mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
	fix.Mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	if _, err := fix.Mgr.Submissions.Prompt(context.Background(), fix.Sess.ID, "run a bounded local-service workflow"); err != nil {
		testutil.FailErr(t, "fix.Mgr.Prompt failed", err)
	}

	req := rec.LastRequest()
	var commandSchema map[string]any
	for _, meta := range req.Tools {
		if meta.Name == "command" {
			commandSchema = meta.ArgsSchema
			break
		}
	}
	if commandSchema == nil {
		t.Fatal("Investigate request must expose command")
	}
	for _, test := range []struct {
		name  string
		args  map[string]any
		valid bool
	}{
		{"program with capabilities", map[string]any{"command": `MODE=fixture; printf '%s\n' "$MODE"`, "capability_request": map[string]any{"socket_paths": []string{filepath.Join(t.TempDir(), "service.sock")}, "direct_ip": true}}, true},
		{"program string required", map[string]any{"command": 12}, false},
		{"socket path array required", map[string]any{"command": "true", "capability_request": map[string]any{"socket_paths": "service.sock"}}, false},
		{"environment belongs in program", map[string]any{"command": "true", "env": map[string]any{"MODE": "fixture"}}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := tools.ValidateToolArgs(commandSchema, test.args)
			if (err == nil) != test.valid {
				t.Fatalf("actual offered arguments valid=%v want=%v error=%v", err == nil, test.valid, err)
			}
		})
	}

	if _, ok := firstSystemMessage(req.Messages); !ok {
		t.Fatal("Investigate request must include a system prompt")
	}
}

func TestPromptLoopParitySpecPosture(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}},
	}))
	fix := setupContextualToolsFixtureWithLLM(t, api.SessionPostureSpec, rec)
	ctx := context.Background()
	if _, err := fix.Mgr.Submissions.Prompt(ctx, fix.Sess.ID, "hello"); err != nil {
		testutil.FailErr(t, "fix.Mgr.Prompt failed", err)
	}
	for _, tool := range rec.LastRequest().Tools {
		if tool.Name == "task" {
			t.Fatalf("spec prompt must omit task, got %d tools", len(rec.LastRequest().Tools))
		}
	}
}

func TestWorkerAndCoordinatorSharePromptLoop(t *testing.T) {
	fix := setupContextualToolsFixture(t, api.SessionPostureBuild)
	runtime := fix.Mgr.Coordinator.Runtime
	if runtime == nil || fix.Mgr.Runner.Coordinator != runtime {
		t.Fatal("coordinator and turn execution must share one prompt runtime")
	}
	wakeLoop := runtime.CoordinatorLoop()
	coordinatorSnapshot := runtime.PromptLoop()
	coordinatorSnapshot.Context.Deps.SetPromptTurnSurface(fix.Sess.ID, "parent-surface")
	t.Cleanup(func() { runtime.EndPromptTurn(fix.Sess.ID) })
	ctx := context.Background()
	child, err := fix.Mgr.Workers.SpawnChild(ctx, fix.Sess.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileImplementer,
		Prompt:    "implement",
	})
	testutil.FailErr(t, "fix.Mgr.SpawnChild failed", err)
	if child.ParentSessionID != fix.Sess.ID {
		t.Fatalf("child parent=%q, want %q", child.ParentSessionID, fix.Sess.ID)
	}
	t.Cleanup(func() { runtime.EndPromptTurn(child.ID) })
	workerSnapshot := fix.Mgr.Runner.Coordinator.PromptLoop()
	if fix.Mgr.Runner.Coordinator != runtime || fix.Mgr.Coordinator.Runtime != runtime || runtime.CoordinatorLoop() != wakeLoop {
		t.Fatal("worker creation and dependency refresh must retain the shared runtime and wake owner")
	}
	if workerSnapshot == coordinatorSnapshot {
		t.Fatal("prompt turns must receive fresh dependency snapshots")
	}
	if got := runtime.PromptTurnSurfaceID(fix.Sess.ID); got != "parent-surface" {
		t.Fatalf("refreshed worker snapshot lost shared parent state: %q", got)
	}
	workerSnapshot.Context.Deps.SetPromptTurnSurface(child.ID, "child-surface")
	if got := runtime.PromptTurnSurfaceID(child.ID); got != "child-surface" {
		t.Fatalf("coordinator snapshot cannot read shared child state: %q", got)
	}
	if got := runtime.PromptTurnSurfaceID(fix.Sess.ID); got != "parent-surface" {
		t.Fatalf("child state replaced the parent turn surface: %q", got)
	}
}

func TestWorkerChildPromptUsesToolPolicy(t *testing.T) {
	fix := setupContextualToolsFixture(t, api.SessionPostureBuild)
	ctx := context.Background()
	parent := fix.Sess
	child, err := fix.Mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileImplementer,
		Prompt:    "implement feature",
	})
	testutil.FailErr(t, "fix.Mgr.SpawnChild failed", err)
	profile, err := fix.Mgr.Profiles.ResolvePromptToolProfile(ctx, child.ID)
	testutil.FailErr(t, "fix.Mgr.Profiles.ResolvePromptToolProfile failed", err)
	listed := fix.Mgr.Coordinator.Guards.Policy().ListForPrompt(ctx, child, profile)
	for _, meta := range listed {
		if meta.Name == "task" {
			t.Fatal("worker child must not list task")
		}
	}
	names := make([]string, 0, len(listed))
	for _, meta := range listed {
		names = append(names, meta.Name)
	}
	has := func(name string) bool {
		for _, n := range names {
			if n == name {
				return true
			}
		}
		return false
	}
	if !has("command") {
		t.Fatalf("implementer child must list command on wire, got %v", names)
	}
	for _, retired := range []string{"edit", "replace_lines"} {
		if has(retired) {
			t.Fatalf("implementer child must not list retired tool %q, got %v", retired, names)
		}
	}
}

func TestMockLLMRecoversPersistedToolSchemas(t *testing.T) {
	recorder := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ready"}},
	}))
	fixture := setupContextualToolsFixtureWithLLM(t, api.SessionPostureBuild, recorder)
	eligible := true
	fixture.Mgr.SetCoordinatorTurnFrameSource(stubCoordinatorContext{ctx: api.CoordinatorRunContext{
		WorkflowID:                   "implement",
		CurrentPhase:                 "work",
		WorkflowDefaultExecutionMode: surfacecatalog.ExecutionModeInvestigate,
		WorkflowInvestigateEligible:  &eligible,
	}})
	fixture.Mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	assistantID, callID := uuid.NewString(), uuid.NewString()
	testutil.FailErr(t, "persist schema activation", fixture.Store.Transcript.AppendMessages(t.Context(), fixture.Sess.ID,
		api.Message{ID: assistantID, Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: callID, Name: "request_tools"}}},
		api.Message{ID: uuid.NewString(), Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Tool: "request_tools", ToolCallID: callID, AssistantMessageID: assistantID,
			Outcome: api.ToolResultOutcomeCompleted, Content: `{"need":"run the local service","loaded":["command"]}`,
			Invocation: &api.InvocationReceipt{Tool: "request_tools", ToolCallID: callID, Owner: "tool_surface", Status: api.InvocationStatusCompleted, Invoked: true},
		}},
	))
	// request_tools records the standing set it produced.
	_, err := fixture.Store.Turns.PutTurnLoadReceipt(t.Context(), store.TurnLoadReceipt{
		SessionID: fixture.Sess.ID, Trigger: store.TurnLoadTriggerRequest, ToolCallID: callID,
		Decisions: "{}", StateJSON: "{}",
		Standing: `{"tools":[{"tool":"command","source":"requested","need":"run the local service"}]}`,
	})
	testutil.FailErr(t, "record request receipt", err)
	// Control: a fresh session with the same workflow/posture and no request_tools
	// receipt must NOT offer command on its first provider request.
	controlRecorder := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{
		Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ready"}},
	}))
	controlFixture := setupContextualToolsFixtureWithLLM(t, api.SessionPostureBuild, controlRecorder)
	controlFixture.Mgr.SetCoordinatorTurnFrameSource(stubCoordinatorContext{ctx: api.CoordinatorRunContext{
		WorkflowID:                   "implement",
		CurrentPhase:                 "work",
		WorkflowDefaultExecutionMode: surfacecatalog.ExecutionModeInvestigate,
		WorkflowInvestigateEligible:  &eligible,
	}})
	controlFixture.Mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	_, err = controlFixture.Mgr.Submissions.Prompt(t.Context(), controlFixture.Sess.ID, "start without receipt")
	testutil.FailErr(t, "run control prompt without receipt", err)
	controlReqs := controlRecorder.AllRequests()
	if len(controlReqs) == 0 {
		t.Fatal("control session sent no provider requests")
	}
	for _, meta := range controlReqs[0].Tools {
		if meta.Name == "command" {
			t.Fatal("control session without persisted receipt unexpectedly offered command")
		}
	}

	// A host restart drops the activation cache while retaining the store.
	fixture.Mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
	_, err = fixture.Mgr.Submissions.Prompt(t.Context(), fixture.Sess.ID, "continue after restart")
	testutil.FailErr(t, "resume persisted session", err)
	reqs := recorder.AllRequests()
	if len(reqs) == 0 {
		t.Fatal("resumed session sent no provider requests")
	}
	for _, meta := range reqs[0].Tools {
		if meta.Name == "command" {
			props, _ := meta.ArgsSchema["properties"].(map[string]any)
			if len(meta.ArgsSchema) == 0 || props == nil || props["command"] == nil {
				t.Fatalf("restored command schema lacks current 'command' argument property: %+v", meta.ArgsSchema)
			}
			return
		}
	}
	t.Fatal("first resumed provider request omitted the previously loaded command schema")
}

func TestListedToolsPassRulesEvalWithEmptyArgs(t *testing.T) {
	fix := setupContextualToolsFixture(t, api.SessionPostureBuild)
	ctx := context.Background()
	listed := fix.Mgr.Coordinator.Guards.Policy().ListForPrompt(ctx, fix.Sess, fix.ProfileID)
	for _, meta := range listed {
		if err := fix.Mgr.Coordinator.Guards.Policy().EvaluateInvoke(ctx, fix.Sess, meta.Name, nil); err != nil {
			t.Fatalf("listed tool %q failed rules eval: %v", meta.Name, err)
		}
	}
}

func TestSpecPromptToolCountLessThanBuild(t *testing.T) {
	specFix := setupContextualToolsFixture(t, api.SessionPostureSpec)
	buildFix := setupContextualToolsFixture(t, api.SessionPostureBuild)
	ctx := context.Background()
	specCount := len(specFix.Mgr.Coordinator.Guards.Policy().ListForPrompt(ctx, specFix.Sess, specFix.ProfileID))
	buildCount := len(buildFix.Mgr.Coordinator.Guards.Policy().ListForPrompt(ctx, buildFix.Sess, buildFix.ProfileID))
	if specCount >= buildCount {
		t.Fatalf("spec tool count = %d want < build %d", specCount, buildCount)
	}
}

func TestToolpolicyEngineListInvokeParityEmptyArgs(t *testing.T) {
	fix := setupContextualToolsFixture(t, api.SessionPostureBuild)
	ctx := context.Background()
	listed := fix.Mgr.Coordinator.Guards.Policy().ListForPrompt(ctx, fix.Sess, fix.ProfileID)
	for _, meta := range listed {
		if err := fix.Mgr.Coordinator.Guards.Policy().EvaluateInvoke(ctx, fix.Sess, meta.Name, nil); err != nil {
			t.Fatalf("listed tool %q failed empty-args invoke: %v", meta.Name, err)
		}
	}
}
