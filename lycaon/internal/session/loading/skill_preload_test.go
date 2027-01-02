package loading

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide/decidetest"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	skilltools "github.com/lycaon/lycaon/internal/tools/native/skills"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSkillPreloadRequiresOneQualifiedCatalogMatch(t *testing.T) {
	roster := []skills.Skill{{Name: "first"}, {Name: "second"}}
	for _, tc := range []struct {
		name                     string
		score, threshold, margin float64
		want                     bool
	}{
		{"below", 3.39, 3.4, 0, false}, {"at", 3.4, 3.4, 0, true}, {"disabled", 4, 0, 0, false}, {"invalid", math.NaN(), 3.4, 0, false}, {"infinite", math.Inf(1), 3.4, 0, false},
		{"clear lead", 3.5, 3.2, 0.3, true}, {"close second", 3.5, 3.2, 1.6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ranking := turnload.Ranking{Ranks: []turnload.SkillRank{{Name: "second", Score: tc.score}, {Name: "first", Score: 2}}}
			selected, score := RankedSkillPreload(ranking, roster, turnload.SkillPreloadSpec{PreloadAt: tc.threshold, Margin: tc.margin})
			if (selected != nil) != tc.want {
				t.Fatalf("selection=%v", selected)
			}
			if selected != nil && (selected.Name != "second" || score != tc.score) {
				t.Fatalf("selection=%v score=%v", selected, score)
			}
		})
	}
	selected, _ := RankedSkillPreload(turnload.Ranking{Ranks: []turnload.SkillRank{{Name: "unavailable", Score: 4}}}, roster, turnload.SkillPreloadSpec{PreloadAt: 3.4})
	if selected != nil {
		t.Fatal("selected a skill outside the effective catalog")
	}
}

func TestSkillPreloadRecordsOnlySuccessfulRendering(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true, SessionMode: "agent"}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "new reader", err)
	for _, fail := range []bool{false, true} {
		m := &Service{Ledger: turnload.NewLedger(), hostFacts: testHostFacts}
		m.SetSkillBodyRenderer(func(_ context.Context, _ tools.ToolContext, sk skills.Skill) (string, error) {
			if fail {
				return "", errors.New("render failed")
			}
			return "rendered " + sk.Name, nil
		})
		decision := &Decision{reader: reader, skill: &skills.Skill{Name: "first", Resources: []string{"references/guide.md"}}, skillScore: 3.6}
		m.renderSkillPreload(t.Context(), "s", tools.ToolContext{}, decision)
		wire := transcript.TurnLoadWire(decision.receipt())
		if fail {
			if m.SkillPreload("s") != nil || wire.PreloadedSkill != nil {
				t.Fatal("failed rendering was recorded as a preload")
			}
		} else {
			got := m.SkillPreload("s")
			if got == nil || got.Body != "rendered first" || len(got.Resources) != 1 || got.Resources[0] != "references/guide.md" {
				t.Fatalf("preload=%v", got)
			}
			if wire.PreloadedSkill == nil || wire.PreloadedSkill.Name != "first" {
				t.Fatalf("wire preload=%v", wire.PreloadedSkill)
			}
			if strings.Contains(decision.receipt().Decisions, "rendered first") {
				t.Fatal("receipt identity duplicated the procedure body")
			}
		}
	}

	// An invalid reader withholds the preloaded skill rather than rendering with weaker facts.
	m := &Service{Ledger: turnload.NewLedger(), hostFacts: testHostFacts}
	called := false
	m.SetSkillBodyRenderer(func(_ context.Context, _ tools.ToolContext, sk skills.Skill) (string, error) {
		called = true
		return "rendered " + sk.Name, nil
	})
	decision := &Decision{skill: &skills.Skill{Name: "first"}, skillScore: 3.6}
	m.renderSkillPreload(t.Context(), "s-invalid", tools.ToolContext{}, decision)
	if called || m.SkillPreload("s-invalid") != nil {
		t.Fatalf("invalid reader rendered preload: called=%t preload=%+v", called, m.SkillPreload("s-invalid"))
	}
}

func TestSelectSkillPreloadGatesStockSkillsByTurnOfferedTools(t *testing.T) {
	roster := []skills.Skill{
		{
			Name:        "review-accessibility",
			Description: "Audit the rendered web page for accessibility.",
			Body:        "Use `measure_page` and `page_open` to inspect the live page, and optionally {% if profile_has_capture_page %}`capture_page`{% endif %}.",
		},
		{
			Name:         "user-skill",
			Description:  "Custom project skill.",
			Body:         "Use `measure_page` to inspect the page.",
			UserProvided: true,
		},
	}
	spec := turnload.Catalog{Turn: turnload.TurnSpec{DeadlineMS: 500, Skills: turnload.SkillPreloadSpec{PreloadAt: 3.4, Margin: 0.3}}}
	sess := &api.Session{ID: "s1"}

	// Absent required tools exclude the stock skill.
	m := &Service{
		hostFacts: testHostFacts,
		Ledger:    turnload.NewLedger(),
		decider:   &decidetest.Fake{Scores: []float64{3.8}},
		skills: func(context.Context, *api.Session, string, []string) ([]skills.Skill, []extpacks.Diagnostic, error) {
			return roster[:1], nil, nil
		},
	}
	m.SetSkillBodyRenderer(func(_ context.Context, _ tools.ToolContext, sk skills.Skill) (string, error) {
		return sk.Body, nil
	})
	decision := &Decision{
		catalog:  spec,
		floor:    []string{"command", "read"},
		decision: turnload.Decision{Tools: map[string]float64{"edit": 0.8, "write": 0.9}},
	}
	m.selectSkillPreload(t.Context(), sess, "coordinator", "make a graphical web page tic tac toe", decision)
	if decision.skill != nil {
		t.Fatalf("stock skill with unoffered required tools was preloaded: %+v", decision.skill)
	}

	// Offered required tools admit the stock skill even when optional tools are absent.
	m.Ledger.Activate(sess.ID, []string{"measure_page"}, "measure page geometry")
	decision = &Decision{
		catalog:  spec,
		floor:    []string{"command", "read"},
		decision: turnload.Decision{Tools: map[string]float64{"page_open": 0.9}},
	}
	m.selectSkillPreload(t.Context(), sess, "coordinator", "audit the web page accessibility", decision)
	if decision.skill == nil || decision.skill.Name != "review-accessibility" {
		t.Fatalf("eligible stock skill was not selected: %+v", decision.skill)
	}

	// User-provided skills remain eligible regardless of offered tools.
	m.Ledger = turnload.NewLedger()
	m.skills = func(context.Context, *api.Session, string, []string) ([]skills.Skill, []extpacks.Diagnostic, error) {
		return roster[1:], nil, nil
	}
	decision = &Decision{
		catalog: spec,
		floor:   []string{"command"},
	}
	m.selectSkillPreload(t.Context(), sess, "coordinator", "custom project workflow", decision)
	if decision.skill == nil || decision.skill.Name != "user-skill" {
		t.Fatalf("user-provided skill was blocked by tool gating: %+v", decision.skill)
	}
}

func surfaceReaderForTest(t *testing.T, surfaceID string) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	plan, err := prompts.CompileSurfacePlan(surfaceID, 1)
	testutil.FailErr(t, "compile surface plan", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		HasGit:      true,
		WebSearch:   true,
		SessionMode: "agent",
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: surfaceID,
		Plan:      plan,
		Offered:   plan.ImmediateNames(),
	})
	testutil.FailErr(t, "new reader", err)
	return reader
}

func preloadRenderService(t *testing.T) *Service {
	t.Helper()
	read := &skilltools.SkillsReadTool{
		TemplateVars: func(_ context.Context, tctx tools.ToolContext) (map[string]any, error) {
			return prompts.SkillVars(tctx.Turn.Reader)
		},
		PackConfiguration: func(context.Context, tools.ToolContext, string) map[string]any {
			return map[string]any{"mode": "bounded"}
		},
	}
	m := &Service{Ledger: turnload.NewLedger(), hostFacts: testHostFacts}
	m.SetSkillBodyRenderer(read.RenderBody)
	return m
}

func TestRenderSkillPreloadUsesLiveCoordinatorSurfaceAndPackConfig(t *testing.T) {
	m := preloadRenderService(t)
	sk := &skills.Skill{
		Name:   "orchestrate",
		PackID: "example/pack",
		Body:   "req:{% if profile_has_request_tools %}yes{% else %}no{% endif %} cfg:{{ configuration.mode }}",
	}
	for _, tc := range []struct {
		sessID, surfaceID, want string
	}{
		{"s", "implement_routing", "req:yes cfg:bounded"},
		{"s2", "implement_dispatch", "req:no cfg:bounded"},
		{"s3", "workflow_compose", "req:no cfg:bounded"},
	} {
		decision := &Decision{reader: surfaceReaderForTest(t, tc.surfaceID), skill: sk, skillScore: 3.6}
		m.renderSkillPreload(t.Context(), tc.sessID, tools.ToolContext{Turn: tools.InvocationTurn{TurnSurfaceID: tc.surfaceID}}, decision)
		got := m.SkillPreload(tc.sessID)
		if got == nil || got.Body != tc.want {
			t.Fatalf("%s surface preload = %#v, want %q", tc.surfaceID, got, tc.want)
		}
	}
}

func TestRenderSkillPreloadKeepsProjectSkillLiteral(t *testing.T) {
	m := preloadRenderService(t)
	const body = "literal {{ configuration.mode }} {% if profile_has_command %}cmd{% endif %}"
	decision := &Decision{
		reader:     surfaceReaderForTest(t, "implement_routing"),
		skill:      &skills.Skill{Name: "project-skill", Project: true, Body: body},
		skillScore: 3.6,
	}
	m.renderSkillPreload(t.Context(), "s", tools.ToolContext{Turn: tools.InvocationTurn{TurnSurfaceID: "implement_routing"}}, decision)
	got := m.SkillPreload("s")
	if got == nil || got.Body != body {
		t.Fatalf("project skill body was evaluated: %#v", got)
	}
}

func TestDecisionReaderKeepsUnloadedLoadableToolsDeferred(t *testing.T) {
	m := &Service{Ledger: turnload.NewLedger(), hostFacts: testHostFacts}
	sess := &api.Session{ID: "s-deferred"}
	decision := &Decision{
		floor:    []string{"command", "request_tools", "skills_read"},
		loadable: []string{"web_search", "fetch_url"},
	}
	reader, err := m.decisionReader(t.Context(), sess, prompts.CoordinatorProfileID, decision)
	testutil.FailErr(t, "decisionReader", err)
	if reader.Held()["web_search"] || reader.Held()["fetch_url"] {
		t.Fatalf("unloaded loadable tools were promoted to Held: %v", reader.Held())
	}
	vars, err := prompts.SkillVars(reader)
	testutil.FailErr(t, "SkillVars", err)
	canRequest, _ := vars["profile_can_request"].(map[string]bool)
	if !canRequest["web_search"] || !canRequest["fetch_url"] {
		t.Fatalf("unloaded loadable tools missing from profile_can_request: %#v", vars["profile_can_request"])
	}
}

func TestTurnDecisionHoldsEnginePriorityAcrossBothCalls(t *testing.T) {
	fake := &decidetest.Fake{Scores: []float64{3.8}}
	m := &Service{
		hostFacts: testHostFacts,
		Ledger:    turnload.NewLedger(),
		decider:   fake,
		skills: func(context.Context, *api.Session, string, []string) ([]skills.Skill, []extpacks.Diagnostic, error) {
			return []skills.Skill{{Name: "user-skill", Description: "Custom project skill.", Body: "Do the work.", UserProvided: true}}, nil, nil
		},
	}
	m.SetSkillBodyRenderer(func(_ context.Context, _ tools.ToolContext, sk skills.Skill) (string, error) {
		return sk.Body, nil
	})
	decision := &Decision{
		catalog: turnload.Catalog{Turn: turnload.TurnSpec{DeadlineMS: 500, Skills: turnload.SkillPreloadSpec{PreloadAt: 3.4, Margin: 0.3}}},
		floor:   []string{"command"},
	}
	candidates := turnload.ToolCandidates([]turnload.ToolCard{{Name: "edit", Description: "Edit a file."}})
	m.decideTurn(t.Context(), &api.Session{ID: "s1"}, "coordinator", "custom project workflow", decision, candidates)
	want := []string{"hold", "decide", "rank", "release"}
	if len(fake.Calls) != len(want) {
		t.Fatalf("calls=%v want %v", fake.Calls, want)
	}
	for i, call := range want {
		if fake.Calls[i] != call {
			t.Fatalf("calls=%v want %v", fake.Calls, want)
		}
	}
}

// testHostFacts is a one-root session with the shipped profiles.
func testHostFacts(context.Context, *api.Session, string) (prompts.HostFacts, error) {
	profiles, err := sandbox.LoadToolProfiles()
	if err != nil {
		return prompts.HostFacts{}, err
	}
	return prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true, SessionMode: "agent"}, nil
}
