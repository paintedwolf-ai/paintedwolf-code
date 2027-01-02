package assembly

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRenderSystemPromptUnknownAgentFallsBack(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	engine := &AssemblyEngine{}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: root}),
	}))
	sess := &api.Session{AgentType: "nonexistent-agent-xyz", WorkspacePath: t.TempDir()}
	pe, _, err := testPromptSurface(engine).projectPromptsSnapshot(context.Background(), sess)
	testutil.FailErr(t, "engine.projectPromptsSnapshot failed", err)
	toolProfiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles failed", err)
	plan, err := prompts.CompileSurfacePlan("implement_routing", 1)
	testutil.FailErr(t, "CompileSurfacePlan failed", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    toolProfiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "implement_routing",
		Plan:      plan,
		Offered:   (plan).ImmediateNames(),
	})
	testutil.FailErr(t, "NewReader failed", err)
	fallbackVars, err := prompts.Vars(reader, map[string]any{"project_dir": t.TempDir()})
	testutil.FailErr(t, "Vars failed", err)
	out, err := testPromptSurface(engine).renderSystemPromptWithEngine(context.Background(), pe, sess,
		inject.CoordinatorTurnFrame{}, nil, "agents/coordinator-core.md", fallbackVars)
	testutil.FailErr(t, "engine.renderSystemPromptWithEngine failed", err)
	if strings.TrimSpace(out) == "" {
		t.Fatal("expected fallback template render")
	}
}

func TestReviewEvidenceUnitsRenderOnTheReviewSurface(t *testing.T) {
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: kickTestRoot(t)})
	engine := &AssemblyEngine{}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{Prompts: pe, Selection: &selectionFixture{}}))
	sess := &api.Session{ID: "review", AgentType: "coordinator", Posture: api.SessionPostureVet, WorkspacePath: t.TempDir()}
	reviewFrame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{
		PhaseCoordinatorSurface: "review_adjudicate",
		AllowedAgents:           []string{"skeptic", "web-researcher"},
	}}
	surface := testPromptSurface(engine)
	reviewOut, err := surface.renderCoordinatorStablePrompt(t.Context(), pe, "", sess, reviewFrame, nil, nil,
		map[string]any{"project_dir": sess.WorkspacePath})
	testutil.FailErr(t, "render review evidence units", err)
	if profile, _ := surface.coordinatorProfile(t.Context(), sess, reviewFrame, nil, nil); profile.SurfaceID != "review_adjudicate" {
		t.Fatalf("surface = %q, want review_adjudicate", profile.SurfaceID)
	}
	// Selected review_adjudicate mode contribution must appear in the rendered prompt.
	if !strings.Contains(reviewOut, "## Review adjudication") || !strings.Contains(reviewOut, "`verdicts`") {
		t.Fatalf("review_adjudicate standing prompt missing review mode contribution:\n%s", reviewOut)
	}

	// Excluded control: implement_investigate does not render the review adjudication mode contribution.
	investigateSess := &api.Session{ID: "investigate", AgentType: "coordinator", Posture: api.SessionPostureBuild, WorkspacePath: sess.WorkspacePath}
	investigateFrame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{
		PhaseCoordinatorSurface: "implement_investigate",
	}}
	investigateOut, err := testPromptSurface(engine).renderCoordinatorStablePrompt(t.Context(), pe, "", investigateSess, investigateFrame, nil, nil,
		map[string]any{"project_dir": investigateSess.WorkspacePath})
	testutil.FailErr(t, "render investigate control", err)
	if strings.Contains(investigateOut, "## Review adjudication") {
		t.Fatalf("implement_investigate control must not include review_adjudicate mode contribution")
	}
}

func TestCoordinatorUnitsKeepLoadedToolsAndWebGate(t *testing.T) {
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: kickTestRoot(t)})
	for _, webEnabled := range []bool{false, true} {
		engine := &AssemblyEngine{}
		engine.SetDeps(withTestTurnReader(AssemblyDeps{
			Prompts:          pe,
			WebSearchEnabled: func() bool { return webEnabled },
			Selection:        &selectionFixture{loaded: map[string]bool{"secret_generate": true, "fetch_url": true}},
		}))
		sess := &api.Session{ID: "loaded", AgentType: "coordinator", Posture: api.SessionPostureBuild, WorkspacePath: t.TempDir()}
		frame := inject.CoordinatorTurnFrame{RunContext: api.CoordinatorRunContext{PhaseCoordinatorSurface: "implement_investigate"}}
		out, err := testPromptSurface(engine).renderCoordinatorStablePrompt(t.Context(), pe, "", sess, frame, nil, nil,
			map[string]any{"project_dir": sess.WorkspacePath})
		testutil.FailErr(t, "render loaded tool guidance", err)
		if !strings.Contains(out, "For new random material use `secret_generate`") {
			t.Fatal("loaded secret_generate tool guidance missing")
		}
		if strings.Contains(out, "Use `fetch_url` for readable web research") != webEnabled {
			t.Fatalf("fetch guidance does not match web enabled=%v", webEnabled)
		}
	}
}

// modelWindows answers each model's context window.
type modelWindows map[string]int

func (w modelWindows) ContextLength(_, model string) int { return w[model] }

func TestWorkerPromptRendersTheBriefLimitReportsAreCheckedAgainst(t *testing.T) {
	catalog := modelinfo.DefaultModelContextWindows()
	windows := modelWindows{}
	parents := map[string]*api.Session{}
	sizes := []int{catalog.FallbackTrueWindow}
	for _, rule := range catalog.Windows {
		sizes = append(sizes, rule.ContextWindow)
	}
	for i, w := range sizes {
		model := fmt.Sprintf("served-%d", i)
		windows[model] = w
		parents["parent-"+model] = &api.Session{ID: "parent-" + model, ProviderID: "hosted", Model: model}
	}
	limits := sessionlimits.New(settings.DefaultSessionLimits(), nil)
	limits.SetModelSources(nil, windows)
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: filepath.Join("..", "..", "..")})
	engine := &AssemblyEngine{}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{
		Prompts: pe,
		WorkerSummaryMaxChars: func(ctx context.Context, child *api.Session) (int, error) {
			return limits.WorkerSummaryMaxChars(ctx, parents[child.ParentSessionID])
		},
	}))
	surface := testPromptSurface(engine)
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "effective catalog", err)
	contract, err := prompts.LoadPersonaContractWithCatalog(eff)
	testutil.FailErr(t, "persona contract", err)
	consumers, err := prompts.IndexReaderFactConsumers(eff)
	testutil.FailErr(t, "reader fact consumers", err)
	if len(consumers.RawConsumersFor("worker_summary_max_chars")) == 0 {
		t.Fatal("no stock prompt template consumes worker_summary_max_chars")
	}
	distinct := map[int]bool{}
	reporting := 0
	for _, agent := range contract.WorkerAgentIDs() {
		for id, parent := range parents {
			enforced, lookupErr := limits.WorkerSummaryMaxChars(t.Context(), parent)
			if lookupErr != nil {
				t.Fatal(lookupErr)
			}
			distinct[enforced] = true
			sess := &api.Session{ID: agent + "-" + id, ParentSessionID: id, AgentType: agent, Posture: api.SessionPostureBuild, WorkspacePath: t.TempDir()}
			reader, err := surface.workerTurnReader(t.Context(), sess, inject.CoordinatorTurnFrame{}, nil)
			testutil.FailErr(t, "worker reader", err)
			if writes, _ := reader.Facts()["can_write"].(map[string]bool); !writes["deliveries_insert"] {
				continue
			}
			reporting++
			baseVars := map[string]any{"project_dir": sess.WorkspacePath}
			workerVars, err := surface.workerHostValues(t.Context(), sess, baseVars)
			testutil.FailErr(t, "worker host values", err)
			if got, ok := workerVars["worker_summary_max_chars"].(int); !ok || got != enforced {
				t.Errorf("%s, window %d: worker_summary_max_chars = %v, want enforced brief limit %d", agent, windows[parent.Model], workerVars["worker_summary_max_chars"], enforced)
			}
			pe, _, err := surface.projectPromptsSnapshot(t.Context(), sess)
			testutil.FailErr(t, "prompt snapshot", err)
			_, err = surface.renderSystemPromptWithEngine(t.Context(), pe, sess, inject.CoordinatorTurnFrame{}, nil, "", baseVars)
			testutil.FailErr(t, "render worker prompt", err)
		}
	}
	if reporting == 0 {
		t.Fatal("no worker agent delivers a result")
	}
	if len(distinct) < 2 {
		t.Fatalf("brief limits %v do not follow the receiving coordinator's window", distinct)
	}
}

func TestReportLimitFollowsParentLinkAcrossPersonas(t *testing.T) {
	t.Parallel()
	contract, err := prompts.LoadPersonaContract()
	testutil.FailErr(t, "load worker personas", err)
	coordinator, err := agentdef.CoordinatorAgent()
	testutil.FailErr(t, "load coordinator", err)
	missing := errors.New("parent unavailable")
	engine := &AssemblyEngine{}
	engine.SetDeps(withTestTurnReader(AssemblyDeps{
		WorkerSummaryMaxChars: func(context.Context, *api.Session) (int, error) {
			return 0, missing
		},
	}))
	surface := testPromptSurface(engine)
	agents := contract.WorkerAgentIDs()
	if len(agents) == 0 {
		t.Fatal("no worker personas")
	}
	for _, agent := range append(agents, coordinator, "") {
		for _, parent := range []string{"", "  ", "recipient"} {
			session := &api.Session{ID: "session", ParentSessionID: parent, AgentType: agent}
			_, err := surface.workerHostValues(t.Context(), session, nil)
			if parent == "recipient" {
				if !errors.Is(err, missing) {
					t.Errorf("child persona %q lost parent failure: %v", agent, err)
				}
			} else if err != nil {
				t.Errorf("root persona %q requested a parent limit: %v", agent, err)
			}
		}
	}
}
