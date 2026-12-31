package session_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/policytest"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubKickWorkerContext struct {
	ctx inject.WorkerLegContext
}

func (s *stubKickWorkerContext) BuildWorkerPromptContext(_ context.Context, _ string, _ *api.Session) (inject.WorkerLegContext, error) {
	return s.ctx, nil
}

type recordingKickPromptEngine struct {
	prompts.PromptTemplateEngine
	kickName string
	kickData map[string]any
}

func (r *recordingKickPromptEngine) RenderKick(ctx context.Context, reader prompts.Reader, name string, data map[string]any) (string, error) {
	if name == "worker-task-started" {
		r.kickName = name
		r.kickData = make(map[string]any, len(data))
		for k, v := range data {
			r.kickData[k] = v
		}
	}
	return r.PromptTemplateEngine.RenderKick(ctx, reader, name, data)
}

// A spawn first renders the task text for the worker it is about to create.
// That text must not use up a turn of the pool.
func TestSpawnedWorkersAlternateOverThePool(t *testing.T) {
	policy := policytest.New(t, llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "coordinator", Model: "coordinator-model"},
		AgentPool: llm.AgentPool{Selection: llm.PoolSelectionRoundRobin, Models: []llm.ModelRef{
			{ProviderID: "first-provider", Model: "first-model"},
			{ProviderID: "second-provider", Model: "second-model"},
		}},
	})
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(repos, session.Models{
		Client:   llm.NewMockProvider(&llm.MockConfig{}),
		Provider: &llm.Service{Policy: policy, Registry: &llm.Registry{}, Router: llm.NewStaticModelRouter(policy)},
		Limits:   settings.DefaultSessionLimits(),
	}, toolstest.NewRegistry())
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agents", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	mgr.Profiles.SetAgentRegistry(agents)
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	for i, want := range []string{"first-model", "second-model", "first-model", "second-model"} {
		_, err := mgr.Workers.WorkerRequestReader(t.Context(), parent.ID, "", orchestration.ProfileImplementer)
		testutil.FailErr(t, "project the uncreated worker", err)
		child, err := mgr.Workers.SpawnChild(t.Context(), parent.ID, api.SpawnChildRequest{AgentType: orchestration.ProfileImplementer, Prompt: "inspect the fixture"})
		testutil.FailErr(t, "spawn worker", err)
		if child.Model != want {
			t.Fatalf("worker %d got model %q, want %q", i, child.Model, want)
		}
	}
}

func TestSpawnChildInjectsWorkerKick(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(sessions, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	wirePromptTestManager(t, mgr)
	engine := &recordingKickPromptEngine{PromptTemplateEngine: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})}
	mgr.SetPromptEngine(engine)
	mgr.SetWorkerContextBuilder(&stubKickWorkerContext{ctx: inject.WorkerLegContext{
		LegID:     "leg-99",
		PhaseID:   "implement",
		AgentType: orchestration.ProfileImplementer,
	}})

	ctx := context.Background()
	parent, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create failed", err)
	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileImplementer,
		Prompt:    "start leg",
	})
	testutil.FailErr(t, "mgr.Workers.SpawnChild failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, child.ID, ""); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	found := false
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role == api.MessageRoleSystem && msg.Origin == api.MessageOriginHost && strings.Contains(msg.Content, "Worker task started") &&
			strings.Contains(msg.Content, orchestration.ProfileImplementer) {
			found = true
		}
	}
	if !found {
		t.Fatalf("messages = %+v", rec.LastRequest().Messages)
	}
	if engine.kickName != "worker-task-started" {
		t.Fatalf("recorded kick name = %q want worker-task-started", engine.kickName)
	}
	if engine.kickData["agent_type"] != orchestration.ProfileImplementer || engine.kickData["leg_id"] != "leg-99" || engine.kickData["phase_id"] != "implement" {
		t.Fatalf("worker kick data = %+v, want agent_type=%q leg_id=leg-99 phase_id=implement", engine.kickData, orchestration.ProfileImplementer)
	}
}

func TestSpawnChildInjectsImplementModeWorkerKick(t *testing.T) {
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(sessions, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	wirePromptTestManager(t, mgr)
	engine := &recordingKickPromptEngine{PromptTemplateEngine: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})}
	mgr.SetPromptEngine(engine)
	// No worker context builder — implement-mode task() spawn has empty leg_id.

	ctx := context.Background()
	parent, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create failed", err)
	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfilePathExplorer,
		Prompt:    "survey foo.html structure",
	})
	testutil.FailErr(t, "mgr.Workers.SpawnChild failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, child.ID, ""); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	var kickText, promptText string
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role == api.MessageRoleSystem && msg.Origin == api.MessageOriginHost && strings.Contains(msg.Content, "Worker task started") {
			kickText = msg.Content
		}
		if msg.Role == api.MessageRoleUser && strings.Contains(msg.Content, "survey foo.html structure") {
			promptText = msg.Content
		}
	}
	if kickText == "" || promptText == "" {
		t.Fatalf("messages = %+v", rec.LastRequest().Messages)
	}
	if strings.Contains(kickText, "CompletionCriteria") || strings.Contains(kickText, "leg ``") {
		t.Fatalf("implement-mode kick must not reference workflow leg metadata: %q", kickText)
	}
	if engine.kickData["agent_type"] != orchestration.ProfilePathExplorer || engine.kickData["leg_id"] != "" || engine.kickData["phase_id"] != "" {
		t.Fatalf("no-builder worker kick data = %+v, want agent_type=%q with empty leg_id/phase_id", engine.kickData, orchestration.ProfilePathExplorer)
	}
}

func TestSpawnChildMissingKickTemplateSoftFails(t *testing.T) {
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(sessions, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	oartest.InstallCloseoutPolicy(t, mgr)
	// No SetPromptEngine — worker kick queue is a no-op.
	ctx := context.Background()
	parent, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create failed", err)
	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{AgentType: "implementer", Prompt: "hi"})
	testutil.FailErr(t, "mgr.Workers.SpawnChild failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, child.ID, "hi"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
}

func TestListToolsForPromptSpecOffersWorkersNotDelegation(t *testing.T) {
	fix := setupContextualToolsFixture(t, api.SessionPostureSpec)
	ctx := context.Background()
	listed, err := fix.Mgr.Coordinator.Guards.Policy().ListForPrompt(ctx, fix.Sess, fix.ProfileID)
	testutil.FailErr(t, "list tools", err)
	if !hasTool(listed, "task") || hasTool(listed, "plan_from_blueprint") {
		t.Fatalf("spec posture must offer research workers and hide delegation tools, got %v", toolNames(listed))
	}
	assertPromptCommand(t, listed)
	if !hasTool(listed, "workflow_compose") {
		t.Fatal("expected workflow_compose visible in spec posture")
	}
	surface, err := fix.Executor.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{ProfileID: fix.ProfileID, SurfaceID: "observe_plan"}, nil)
	testutil.FailErr(t, "capture read-only planning surface", err)
	for _, class := range []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress} {
		effects, err := toolcontract.NewCommandEffects(class)
		testutil.FailErr(t, "declare command effect", err)
		if surface.AllowsEffects(effects) != (class == toolcontract.CommandReadOnly) {
			t.Fatalf("planning surface has incorrect effect restriction for %q", class)
		}
	}
}

func TestListToolsForPromptBuildShowsDelegation(t *testing.T) {
	fix := setupContextualToolsFixture(t, api.SessionPostureBuild)
	ctx := context.Background()
	listed, err := fix.Mgr.Coordinator.Guards.Policy().ListForPrompt(ctx, fix.Sess, fix.ProfileID)
	testutil.FailErr(t, "list tools", err)
	if !hasTool(listed, "plan_from_blueprint") {
		t.Fatalf("build posture must show plan_from_blueprint, got %v", toolNames(listed))
	}
	if !hasTool(listed, "task") {
		t.Fatal("expected task visible in build posture")
	}
}

func TestListToolsForPromptCoordinatorCeiling(t *testing.T) {
	fix := setupContextualToolsFixture(t, api.SessionPostureBuild)
	ctx := context.Background()
	listed, err := fix.Mgr.Coordinator.Guards.Policy().ListForPrompt(ctx, fix.Sess, fix.ProfileID)
	testutil.FailErr(t, "list tools", err)
	assertPromptCommand(t, listed)
	for _, name := range []string{"plan_from_blueprint", "task"} {
		if !hasTool(listed, name) {
			t.Fatalf("coordinator profile should list %q", name)
		}
	}
	surface, err := fix.Executor.Metadata.FreezeProgramSurface(ctx, platform.ToolFilter{ProfileID: fix.ProfileID, SurfaceID: "implement_investigate"}, nil)
	testutil.FailErr(t, "capture coordinator investigation surface", err)
	for _, class := range []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress} {
		effects, err := toolcontract.NewCommandEffects(class)
		testutil.FailErr(t, "declare command effect", err)
		if !surface.AllowsEffects(effects) {
			t.Fatalf("coordinator investigation should allow effect %q", class)
		}
	}
}

func TestTranscriptPageProjectsToolStepWithoutChangingModelHistory(t *testing.T) {
	st := storetest.New(t, "project")
	mgr := session.NewHost(st, session.Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	sess, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "project")
	testutil.FailErr(t, "create session", err)
	step := api.Message{ID: "step", Role: api.MessageRoleAssistant, Content: "internal tool explanation",
		ToolCalls: []api.ToolCall{{ID: "call", Name: "wait"}}, Visibility: api.MessageVisibilityTranscript}
	note := api.Message{ID: "note", Role: api.MessageRoleAssistant, Content: "The CLI implementation is ready.", Visibility: api.MessageVisibilityTranscript}
	testutil.FailErr(t, "append step and progress note", st.Transcript.AppendMessages(t.Context(), sess.ID, step, note))
	page, err := mgr.Runner.Transcript.GetTranscriptPage(t.Context(), sess.ID, api.TranscriptPageQuery{})
	testutil.FailErr(t, "read transcript", err)
	if len(page.Messages) != 2 || page.Messages[0].Content != "" || len(page.Messages[0].ToolCalls) != 1 || page.Messages[1].Content != note.Content {
		t.Fatalf("transcript lost cards or progress note: %+v", page.Messages)
	}
	history, err := mgr.Runner.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read model history", err)
	if len(history) != 2 || history[0].Content != step.Content {
		t.Fatalf("model history changed: %+v", history)
	}
}

// A worker that is given copied text has read text this app did not author, also
// when its coordinator's record does not say so yet.
func TestAWorkerGivenCopiedTextHoldsUntrustedContent(t *testing.T) {
	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(st, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create coordinator", err)
	for _, copied := range []bool{false, true} {
		child, err := mgr.Workers.SpawnChild(t.Context(), parent.ID, api.SpawnChildRequest{AgentType: orchestration.ProfileImplementer, Prompt: "look", Copied: copied})
		testutil.FailErr(t, "spawn", err)
		if got := st.Evidence.SessionUntrustedContent(child.ID); got != copied {
			t.Errorf("copied = %t: the worker holds untrusted content = %t", copied, got)
		}
	}
}

func TestSessionUntrustedContentFreshIsClean(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create", err)
	if store.Evidence.SessionUntrustedContent(sess.ID) {
		t.Fatal("fresh session must not be untrusted")
	}
	got, err := store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get", err)
	if got.UntrustedContent {
		t.Fatal("Get wire field must be false for fresh session")
	}
}

func TestSessionUntrustedContentWebAndMCP(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create", err)

	if err := store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, evidence.Record{
		Handle: "read#1", Kind: "file", Shape: evidence.ShapeFileRegion, SourceTool: "read",
	}); err != nil {
		testutil.FailErr(t, "upsert read", err)
	}
	if store.Evidence.SessionUntrustedContent(sess.ID) {
		t.Fatal("read must not mark untrusted")
	}

	if err := store.Evidence.UpsertEvidenceRecord(ctx, sess.ID, evidence.Record{
		Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "fetch_url",
		URL: "https://example.com/a",
	}); err != nil {
		testutil.FailErr(t, "upsert fetch_url", err)
	}
	if !store.Evidence.SessionUntrustedContent(sess.ID) {
		t.Fatal("fetch_url must mark untrusted")
	}

	sess2, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create 2", err)
	if err := store.Evidence.UpsertEvidenceRecord(ctx, sess2.ID, evidence.Record{
		Handle: "mcp#1", Kind: "mcp", Shape: evidence.ShapeOpaque, SourceTool: "mcp_docs_get",
	}); err != nil {
		testutil.FailErr(t, "upsert mcp", err)
	}
	if !store.Evidence.SessionUntrustedContent(sess2.ID) {
		t.Fatal("any MCP tool must mark untrusted")
	}

	sess3, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create 3", err)
	if err := store.Evidence.UpsertEvidenceRecord(ctx, sess3.ID, evidence.Record{
		Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "web_search",
	}); err != nil {
		testutil.FailErr(t, "upsert web_search", err)
	}
	if !store.Evidence.SessionUntrustedContent(sess3.ID) {
		t.Fatal("web_search must mark untrusted")
	}
}

func TestSessionUntrustedContentSpawnInheritance(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	if err := store.Evidence.UpsertEvidenceRecord(ctx, parent.ID, evidence.Record{
		Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "fetch_url",
		URL: "https://example.com",
	}); err != nil {
		testutil.FailErr(t, "upsert parent", err)
	}

	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{AgentType: "implementer", Prompt: "do work"})
	testutil.FailErr(t, "SpawnChild", err)
	if !child.UntrustedContent {
		t.Fatal("spawned child must be born untrusted when parent is")
	}
	if !store.Evidence.SessionUntrustedContent(child.ID) {
		t.Fatal("child SessionUntrustedContent must be true after inherit seed")
	}

	clean, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create clean parent", err)
	cleanChild, err := mgr.Workers.SpawnChild(ctx, clean.ID, api.SpawnChildRequest{AgentType: "implementer", Prompt: "do work"})
	testutil.FailErr(t, "SpawnChild clean", err)
	if cleanChild.UntrustedContent || store.Evidence.SessionUntrustedContent(cleanChild.ID) {
		t.Fatal("child of trusted parent must stay clean until its own untrusted ingest")
	}
}

// A start that stops after it stored the chat leaves one that the next start of the same job
// completes, with all that a worker chat takes from its parent.
func TestInterruptedWorkerStartKeepsOneChat(t *testing.T) {
	ctx := t.Context()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Limits: settings.DefaultSessionLimits()}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	testutil.FailErr(t, "mark parent untrusted", store.Evidence.SeedUntrustedContent(ctx, parent.ID))
	for _, job := range []string{"job-1", "job-2"} {
		_, err := store.DB().ExecContext(ctx, `INSERT INTO worker_jobs (id, project_id, parent_session_id, agent_type, prompt, brief, created_at)
			VALUES (?, ?, ?, 'implementer', 'do work', '', ?)`, job, testdbseed.DefaultProjectID, parent.ID, timelayout.Format(time.Now().UTC()))
		testutil.FailErr(t, "insert "+job, err)
	}
	request := api.SpawnChildRequest{AgentType: "implementer", Prompt: "do work", WorkerJobID: "job-1"}
	stored, err := store.Sessions.CreateChild(ctx, parent, request)
	testutil.FailErr(t, "store chat", err)

	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, request)
	testutil.FailErr(t, "start again", err)
	if child.ID != stored.ID || !store.Evidence.SessionUntrustedContent(child.ID) {
		t.Fatalf("second start has chat %s (untrusted %v), want %s", child.ID, child.UntrustedContent, stored.ID)
	}
	messages, err := store.Transcript.GetMessages(ctx, child.ID)
	testutil.FailErr(t, "read chat", err)
	if len(messages) != 1 {
		t.Fatalf("assignment was given %d times", len(messages))
	}
	request.WorkerJobID = "job-2"
	other, err := mgr.Workers.SpawnChild(ctx, parent.ID, request)
	testutil.FailErr(t, "start another job", err)
	if other.ID == child.ID {
		t.Fatal("two jobs share a chat")
	}
}

func TestMergeWorkerUntrustedIntoParent(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: orchestration.ProfileWebResearcher})
	testutil.FailErr(t, "create child", err)

	childURL := "https://docs.example.com/page"
	if err := store.Evidence.UpsertEvidenceRecord(ctx, child.ID, evidence.Record{
		Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "fetch_url",
		URL: childURL, Fidelity: evidence.FidelityStructured,
	}); err != nil {
		testutil.FailErr(t, "upsert child url", err)
	}

	testdbseed.InsertWorkerJob(t, store.DB(), "job-web-1", child.ID)
	if _, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Status:         string(api.WorkerSummaryStatusComplete),
		Summary:        "research done",
		JobID:          "job-web-1",
		ChildSessionID: child.ID,
		AgentType:      orchestration.ProfileWebResearcher,
	}); err != nil {
		testutil.FailErr(t, "AppendWorkerSummary", err)
	}
	if !store.Evidence.SessionUntrustedContent(parent.ID) {
		t.Fatal("web-researcher summary ingest must mark parent untrusted")
	}
	parentEv, err := store.Evidence.LoadLedger(ctx, parent.ID)
	testutil.FailErr(t, "LoadLedger parent", err)
	urls := evidence.ObservedURLsSorted(parentEv)
	found := false
	for _, u := range urls {
		if u == childURL {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("parent ledger must include merged child URL; got %v", urls)
	}
}

func TestMergeWorkerUntrustedIntoParentUsesChildEvidenceNotAgentName(t *testing.T) {
	ctx := context.Background()
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: llm.NewMockProvider(&llm.MockConfig{}), Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent", err)
	child, err := store.Sessions.CreateChild(ctx, parent, api.SpawnChildRequest{AgentType: "custom-all-tools"})
	testutil.FailErr(t, "create child", err)
	if err := store.Evidence.UpsertEvidenceRecord(ctx, child.ID, evidence.Record{
		Handle: "web#custom", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "fetch_url",
		URL: "https://example.com/custom", Fidelity: evidence.FidelityStructured,
	}); err != nil {
		testutil.FailErr(t, "upsert child url", err)
	}

	testdbseed.InsertWorkerJob(t, store.DB(), "job-custom", child.ID)
	if _, err := mgr.Workers.Summaries.Append(ctx, parent.ID, workeroutcomes.SummaryInput{
		Status:  string(api.WorkerSummaryStatusComplete),
		Summary: "done", JobID: "job-custom", ChildSessionID: child.ID, AgentType: "custom-all-tools",
	}); err != nil {
		testutil.FailErr(t, "AppendWorkerSummary", err)
	}
	if !store.Evidence.SessionUntrustedContent(parent.ID) {
		t.Fatal("custom worker with untrusted evidence must mark parent untrusted")
	}

	cleanParent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create clean parent", err)
	cleanChild, err := store.Sessions.CreateChild(ctx, cleanParent, api.SpawnChildRequest{AgentType: orchestration.ProfileWebResearcher})
	testutil.FailErr(t, "create clean child", err)
	testdbseed.InsertWorkerJob(t, store.DB(), "job-clean", cleanChild.ID)
	if _, err := mgr.Workers.Summaries.Append(ctx, cleanParent.ID, workeroutcomes.SummaryInput{
		Status:  string(api.WorkerSummaryStatusComplete),
		Summary: "done", JobID: "job-clean", ChildSessionID: cleanChild.ID, AgentType: orchestration.ProfileWebResearcher,
	}); err != nil {
		testutil.FailErr(t, "AppendWorkerSummary clean", err)
	}
	if store.Evidence.SessionUntrustedContent(cleanParent.ID) {
		t.Fatal("agent name without child evidence must not mark parent untrusted")
	}
}

func TestSessionUntrustedContentSQLRebuild(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "untrusted.db")
	hot := store.NewSQL(sqlDB)
	ctx := context.Background()
	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := hot.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create", err)

	if err := hot.Evidence.UpsertEvidenceRecord(ctx, sess.ID, evidence.Record{
		Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "web_search",
	}); err != nil {
		testutil.FailErr(t, "upsert", err)
	}
	// Cold cache path: new store handle over same DB rebuilds from rows.
	cold := store.NewSQL(sqlDB)
	if !cold.Evidence.SessionUntrustedContent(sess.ID) {
		t.Fatal("SQL rebuild-from-records must report untrusted")
	}
	got, err := cold.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "get", err)
	if !got.UntrustedContent {
		t.Fatal("Get must hydrate untrusted_content after rebuild")
	}
}

func assertPromptCommand(t *testing.T, listed []tools.ToolMeta) {
	t.Helper()
	for _, meta := range listed {
		if meta.Name != "command" {
			continue
		}
		properties, _ := meta.ArgsSchema["properties"].(map[string]any)
		source, _ := properties["command"].(map[string]any)
		if meta.ArgsSchema["type"] != "object" || source["type"] != "string" {
			t.Fatal("command discovery must expose its structured source argument")
		}
		contract, ok := toolcontract.Lookup(meta.Name)
		if !ok || contract.Owner != "processes" || contract.Lifecycle != toolcontract.LifecycleEffectAttempt {
			t.Fatalf("command discovery has incorrect execution contract: %+v", contract)
		}
		return
	}
	t.Fatalf("expected command discovery, got %v", toolNames(listed))
}
