//go:build integration

package session_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/limits/limitstest"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func countRunContextBlocks(msgs []api.Message) int {
	n := 0
	for _, m := range msgs {
		if m.Role == api.MessageRoleSystem && strings.Contains(m.Content, inject.ActiveWorkflowInjectSentinel) {
			n++
		}
	}
	return n
}

func TestRunContextInjectsEveryIteration(t *testing.T) {
	sessionFixture := storetest.New(t)

	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "multi-iter",
		ToolCalls: []llm.MockToolCall{{
			Name: "command",
			Args: map[string]any{"command": "ls"},
		}},
		FollowUpText: "done",
	}}}))
	store := sessionFixture
	reg := toolstest.NewRegistry()
	if err := reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "[]", nil
	}); err != nil {
		testutil.FailErr(t, "register command", err)
	}
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, reg)
	projects := project.NewSQLRegistry(sessionFixture.DB())
	p, err := projecttest.CreateWithRoot(ctx, projects, t.TempDir())
	testutil.FailErr(t, "create project", err)
	mgr.SetProjectRegistry(projects)
	// Reserve one iteration for prose closeout.
	mgr.Limits.SetProvider(limitstest.Iterations(3))
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	mgr.SetCoordinatorTurnFrameSource(&phaseStubCoordinator{
		phase:   "expand",
		brief:   "Coordinate the hotfix workflow.",
		surface: "implement_investigate",
	})

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, p.ID)
	testutil.FailErr(t, "create session in store", err)
	resp, err := mgr.Submissions.Prompt(ctx, sess.ID, "multi-iter start")
	if err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}

	reqs := rec.AllRequests()
	if len(reqs) < 2 {
		msgs, _ := store.Transcript.GetMessages(ctx, sess.ID)
		var offered []string
		if len(reqs) > 0 {
			offered = toolNames(reqs[0].Tools)
		}
		t.Fatalf("expected at least 2 LLM requests, got %d; offered=%v response=%+v messages=%+v", len(reqs), offered, resp, msgs)
	}
	for i, req := range reqs {
		if got := countRunContextBlocks(req.Messages); got != 1 {
			t.Fatalf("iteration %d run context blocks = %d, want 1", i, got)
		}
	}
}

func TestSecondPromptStillGetsRunContextAfterAdvance(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{
		{Pattern: ".", Text: "ok"},
		{Pattern: ".", Text: "ok"},
	}}))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))

	coord := &phaseStubCoordinator{phase: "expand", brief: "phase expand brief"}
	mgr.SetCoordinatorTurnFrameSource(coord)

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "turn one"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	coord.phase = "build"
	coord.brief = "phase build brief"
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "turn two"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	if countRunContextBlocks(rec.LastRequest().Messages) != 1 {
		t.Fatal("expected fresh run context on second user Prompt after phase change")
	}
	foundBrief := false
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role == api.MessageRoleSystem && strings.Contains(msg.Content, "phase build brief") {
			foundBrief = true
		}
	}
	if !foundBrief {
		t.Fatal("expected updated coordinator brief in run context")
	}
}

func TestWorkerLegInjectsEveryIteration(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
		Pattern: "worker-multi",
		ToolCalls: []llm.MockToolCall{{
			Name: "command",
			Args: map[string]any{"command": "cat go.mod"},
		}},
		FollowUpText: "done",
	}}}))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	reg := toolstest.NewRegistry()
	testutil.FailErr(t, "register worker command", reg.Register("command", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		return "module fixture", nil
	}))
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, reg)
	mgr.Profiles.SetAgentRegistry(loadTestAgentRegistry(t))
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	mgr.SetWorkerContextBuilder(&stubWorkerContext{ctx: inject.WorkerLegContext{
		LegID:     "leg-1",
		PhaseID:   "implement",
		Checklist: []string{"Run tests"},
	}})

	parent, err := store.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "mgr.Create failed", err)
	child, err := mgr.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: "implementer",
		Prompt:    "worker-multi go",
	})
	testutil.FailErr(t, "mgr.Workers.SpawnChild failed", err)
	if _, err := mgr.Submissions.Prompt(ctx, child.ID, "worker-multi go"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	reqs := rec.AllRequests()
	if len(reqs) < 2 {
		t.Fatalf("expected 2 requests, got %d", len(reqs))
	}
	legBlocks := func(msgs []api.Message) int {
		n := 0
		for _, m := range msgs {
			if m.Role == api.MessageRoleSystem && strings.Contains(m.Content, inject.WorkerLegInjectSentinel) {
				n++
			}
		}
		return n
	}
	for i, req := range reqs {
		if got := legBlocks(req.Messages); got != 1 {
			t.Fatalf("iteration %d worker context blocks = %d, want 1", i, got)
		}
	}
}

func TestGateBlockedSingleImperativeChannel(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	ctx := context.Background()
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ok"}}}))
	store := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	wirePromptTestManager(t, mgr)
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	hintCfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint registry", err)
	mgr.SetWorkflowHints(hintCfg, nil)
	mgr.SetCoordinatorTurnFrameSource(&phaseStubCoordinator{
		phase:  "implement",
		brief:  "brief",
		failed: []string{"evidence_passed:verify"},
	})
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())

	sess, err := store.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureSpec}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	mgr.Coordinator.Guidance.Emit(context.Background(), sess.ID, anchor.GateBlocked, anchor.Envelope{})
	if _, err := mgr.Submissions.Prompt(ctx, sess.ID, "why blocked"); err != nil {
		testutil.FailErr(t, "mgr.Submissions.Prompt failed", err)
	}
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role == api.MessageRoleSystem && strings.Contains(msg.Content, "WORKFLOW_GATE_UNMET") {
			t.Fatal("gate-blocked kick should suppress WORKFLOW_GATE_UNMET hint")
		}
	}
	var foundKick bool
	for _, msg := range rec.LastRequest().Messages {
		if msg.Role != api.MessageRoleSystem || msg.Origin != api.MessageOriginHost {
			continue
		}
		if strings.Contains(strings.ToLower(msg.Content), "gate") {
			foundKick = true
			break
		}
	}
	if !foundKick {
		t.Fatalf("expected gate-blocked host message in prompt assembly: %+v", rec.LastRequest().Messages)
	}
}
