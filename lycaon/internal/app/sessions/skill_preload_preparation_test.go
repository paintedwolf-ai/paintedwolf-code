package sessions

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/pkg/api"
)

type targetSkillDecider struct {
	targetSkill string
	loadTools   []string
}

func (d targetSkillDecider) Decide(_ context.Context, _ decide.Head, _ any, questions map[string]decide.Question) (decide.Result, error) {
	out := make(decide.Answers, len(questions))
	for id, q := range questions {
		if q.Kind == decide.KindMulti && len(d.loadTools) > 0 {
			probs := make(map[string]float64, len(d.loadTools))
			for _, name := range d.loadTools {
				probs[name] = 1.0
			}
			out[id] = decide.Answer{Kind: q.Kind, Probabilities: probs, Confidence: 1.0}
			continue
		}
		out[id] = decide.Answer{Kind: q.Kind}
	}
	return decide.Result{Answers: out, Engine: decide.Engine{Name: "test", Model: "scripted", Device: "cpu"}}, nil
}

func (d targetSkillDecider) Rank(_ context.Context, _ decide.Head, _ string, candidates []string) ([]float64, decide.Engine, error) {
	scores := make([]float64, len(candidates))
	prefix := "Skill: " + d.targetSkill
	for i, c := range candidates {
		if c == prefix || strings.HasPrefix(c, prefix+"\n") {
			scores[i] = 3.8
		}
	}
	return scores, decide.Engine{Name: "test", Model: "scripted", Device: "cpu"}, nil
}

func (targetSkillDecider) HoldPriority(context.Context) func() { return func() {} }
func (targetSkillDecider) Available() bool                     { return true }
func (targetSkillDecider) Loaded(decide.Head) bool             { return true }
func (targetSkillDecider) Speed() time.Duration                { return 0 }

type stubWorkerTasks struct {
	task *api.WorkerTask
}

func (s stubWorkerTasks) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	if s.task != nil && s.task.ID == id {
		return s.task, true, nil
	}
	return nil, false, nil
}

func TestPreparationBuildPreloadsSkillWithReaderFacts(t *testing.T) {
	cat := extpackstest.StockCatalog(t)
	root := configlayout.FindModuleRoot()
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: root,
		Catalog:    cat,
	})
	testutil.FailErr(t, "build native runtime", err)
	crawler := webresearch.NewCrawler(nil)
	testutil.FailErr(t, "register web tools", webresearch.RegisterToolsWithFactory(rt.Registry, webresearch.ToolDeps{
		Crawler:     crawler,
		Discovery:   webresearch.NewDiscovery(crawler),
		FetchBudget: webresearch.NewFetchBudget(webresearch.DefaultFetchURLLimits()),
	}, nil))

	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(st, session.Models{Limits: settings.DefaultSessionLimits()}, rt.Registry)
	mgr.SetEffectiveCatalogDeps(root, cat, nil)
	mgr.Catalog.SetCatalogViewCache(catalogview.NewCache(root, slog.Default()))
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	mgr.Profiles.SetAgentRegistry(agents)
	mgr.Coordinator.Guards.SetToolMetadata(rt.Executor.Metadata)
	WireSessionToolSources(mgr, rt, nil)
	mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
	mgr.Coordinator.Loading.SetSkillBodyRenderer(rt.Skills.RenderSkillBody)
	mgr.Coordinator.Loading.SetDecider(targetSkillDecider{targetSkill: "research-current-information"})
	mgr.Coordinator.Loading.SetWorkerBriefs(func(context.Context, string) (string, bool, error) {
		return "Check the latest Go release date and cite official notes.", true, nil
	})

	parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture: api.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	child, err := st.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{
		AgentType: "web-researcher",
	})
	testutil.FailErr(t, "create web-researcher session", err)
	mgr.Coordinator.Loading.SetWorkers(stubWorkerTasks{task: &api.WorkerTask{
		ID:              "job-web-1",
		ParentSessionID: parent.ID,
		ChildSessionID:  child.ID,
		AgentType:       child.AgentType,
		Prompt:          "Check the latest Go release date and cite official notes.",
	}})

	assembly, err := mgr.Runner.Preparation.Build(t.Context(), child, child.ID, promptinput.Input{
		Text:        "Check the latest Go release date.",
		TurnKind:    turnkind.User,
		WorkerJobID: "job-web-1",
	}, "msg-open-1")
	testutil.FailErr(t, "Preparation.Build", err)

	if !assembly.ToolCtx.Turn.Reader.Valid() {
		t.Fatalf("Preparation.Build left ToolCtx.Turn.Reader invalid for web-researcher")
	}
	preload := mgr.Coordinator.Loading.SkillPreload(child.ID)
	if preload == nil {
		rec, ok, _ := mgr.Coordinator.Loading.LatestDecision(t.Context(), child.ID)
		t.Fatalf("expected research-current-information to be preloaded for web-researcher (offered=%v requestable=%v held=%v receipt_ok=%t decisions=%s)",
			assembly.ToolCtx.Turn.Reader.Offered(), assembly.ToolCtx.Turn.Reader.Requestable(), assembly.ToolCtx.Turn.Reader.Held(), ok, rec.Decisions)
	}
	if preload.Name != "research-current-information" {
		t.Fatalf("preload.Name = %q, want research-current-information", preload.Name)
	}
	if strings.Contains(preload.Body, "Search is not offered") || strings.Contains(preload.Body, "Fetching is not offered") {
		t.Fatalf("web-researcher preloaded skill claimed offered web tools are missing:\n%s", preload.Body)
	}
	if !strings.Contains(preload.Body, "Run `web_search`") || !strings.Contains(preload.Body, "with `fetch_url`") {
		t.Fatalf("web-researcher preloaded skill did not instruct offered web tools:\n%s", preload.Body)
	}
}

func TestWiredSkillRenderRejectsInvalidReaderWithoutFallback(t *testing.T) {
	rt, sessionID := newWiredSkillHost(t)
	sk := skills.Skill{
		Name:   "research-current-information",
		PackID: "painted-wolf/web-research",
		Body:   "{% if profile_has_web_search %}ok{% else %}Search is not offered{% endif %}",
	}
	_, err := rt.Skills.RenderSkillBody(t.Context(), tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "coordinator", SessionID: sessionID},
	}, sk)
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.SkillTemplateInvalid {
		t.Fatalf("RenderSkillBody with invalid reader = %v, want SKILL_TEMPLATE_INVALID", err)
	}
}

func TestResearchSkillNamesRequestToolsWhenWebToolsAreLoadable(t *testing.T) {
	rt, sessionID := newWiredSkillHost(t)
	cat := extpackstest.StockCatalog(t)
	loadedSkills, _ := extpacks.LoadEffectiveSkills(cat)
	var research skills.Skill
	for _, sk := range loadedSkills {
		if sk.Name == "research-current-information" {
			research = sk
			break
		}
	}
	if research.Name == "" {
		t.Fatal("research-current-information skill not found in stock catalog")
	}
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	plan := toolsurface.Compile([]string{"command", "request_tools", "skills_read"}, []string{"web_search", "fetch_url"})
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_routing",
		Plan:      plan,
		Offered:   plan.ImmediateNames(),
	})
	testutil.FailErr(t, "new reader", err)

	body, err := rt.Skills.RenderSkillBody(t.Context(), tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "coordinator", SessionID: sessionID},
		Turn:     tools.InvocationTurn{Reader: reader, TurnSurfaceID: "implement_routing"},
	}, research)
	testutil.FailErr(t, "RenderSkillBody", err)
	if strings.Contains(body, "Search is not offered") || strings.Contains(body, "Fetching is not offered") {
		t.Fatalf("loadable web tools were described as not offered:\n%s", body)
	}
	if !strings.Contains(body, `request_tools(need="web_search")`) || !strings.Contains(body, `request_tools(need="fetch_url")`) {
		t.Fatalf("loadable web tools did not instruct request_tools:\n%s", body)
	}
}

func TestWiredSkillsCatalogReturnsErrorOnMissingSessionOrInvalidReader(t *testing.T) {
	rt, sessionID := newWiredSkillHost(t)

	// Missing session fails as a real error instead of looking like an empty catalog.
	_, err := rt.Registry.Run(t.Context(), "skills_read", map[string]any{"need": "research-current-information"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "coordinator", SessionID: "missing-session-id"},
	})
	if err == nil {
		t.Fatal("expected error for missing session")
	}
	var reject *toolrejection.ToolReject
	if errors.As(err, &reject) && reject.Code == policycode.SkillUnknown {
		t.Fatalf("missing session returned SKILL_UNKNOWN instead of catalog load error: %v", err)
	}

	// Invalid reader fails as a real error instead of looking like an empty catalog.
	_, err = rt.Registry.Run(t.Context(), "skills_read", map[string]any{"need": "research-current-information"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "coordinator", SessionID: sessionID},
	})
	if err == nil {
		t.Fatal("expected error for invalid reader")
	}
	if errors.As(err, &reject) && reject.Code == policycode.SkillUnknown {
		t.Fatalf("invalid reader returned SKILL_UNKNOWN instead of catalog load error: %v", err)
	}
}
