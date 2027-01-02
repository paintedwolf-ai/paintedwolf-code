package sessions

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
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
	for i, c := range candidates {
		if c == d.targetSkill || strings.HasPrefix(c, d.targetSkill+":") || strings.HasPrefix(c, d.targetSkill+"\n") || strings.HasPrefix(c, d.targetSkill+" ") {
			scores[i] = 5.0
		}
	}
	return scores, decide.Engine{Name: "test", Model: "scripted", Device: "cpu"}, nil
}

func (targetSkillDecider) HoldPriority(context.Context) func() { return func() {} }
func (targetSkillDecider) Available() bool                     { return true }
func (targetSkillDecider) Loaded(decide.Head) bool             { return true }
func (targetSkillDecider) Speed() time.Duration                { return 0 }

func TestPreparationBuildPreloadsSkillWithReaderFacts(t *testing.T) {
	cat := extpackstest.StockCatalog(t)
	root := configlayout.FindModuleRoot()
	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: root,
		Catalog:    cat,
	})
	testutil.FailErr(t, "build native runtime", err)

	st := storetest.New(t, testdbseed.DefaultProjectID)
	mgr := session.NewHost(st, session.Models{Limits: settings.DefaultSessionLimits()}, rt.Registry)
	mgr.SetEffectiveCatalogDeps(root, cat, nil)
	mgr.Catalog.SetCatalogViewCache(catalogview.NewCache(root, slog.Default()))
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	mgr.Profiles.SetAgentRegistry(agents)
	wireSessionToolSources(mgr, rt, nil)
	mgr.Coordinator.Loading.SetSkillBodyRenderer(rt.Skills.RenderSkillBody)
	mgr.Coordinator.Loading.SetDecider(targetSkillDecider{targetSkill: "research-current-information"})
	mgr.Coordinator.Loading.SetWorkerBriefs(func(context.Context, string) (string, bool, error) {
		return "Check the latest Go release date and cite official notes.", true, nil
	})

	parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{
		Posture:       api.SessionPostureBuild,
		WorkspacePath: gitRepoDir(t),
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	child, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{
		ParentSessionID: parent.ID,
		AgentType:       "web-researcher",
		Posture:         api.SessionPostureBuild,
		WorkspacePath:   parent.WorkspacePath,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create web-researcher session", err)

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
		t.Fatalf("expected research-current-information to be preloaded for web-researcher")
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
