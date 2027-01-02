package promptrender

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/webresearch"
	"github.com/lycaon/lycaon/pkg/api"
)

type preloadCellDecider struct {
	skill     string
	loadTools []string
}

func (d preloadCellDecider) Decide(_ context.Context, _ decide.Head, _ any, questions map[string]decide.Question) (decide.Result, error) {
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

func (d preloadCellDecider) Rank(_ context.Context, _ decide.Head, _ string, candidates []string) ([]float64, decide.Engine, error) {
	scores := make([]float64, len(candidates))
	prefix := "Skill: " + d.skill
	for i, c := range candidates {
		if c == prefix || strings.HasPrefix(c, prefix+"\n") {
			scores[i] = 3.8
		}
	}
	return scores, decide.Engine{Name: "test", Model: "scripted", Device: "cpu"}, nil
}

func (preloadCellDecider) HoldPriority(context.Context) func() { return func() {} }
func (preloadCellDecider) Available() bool                     { return true }
func (preloadCellDecider) Loaded(decide.Head) bool             { return true }
func (preloadCellDecider) Speed() time.Duration                { return 0 }

type preloadWorkerTasks struct {
	task *api.WorkerTask
}

func (s preloadWorkerTasks) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	if s.task != nil && s.task.ID == id {
		return s.task, true, nil
	}
	return nil, false, nil
}

func TestPreloadedSkillMatchesTurnReaderThroughPreparation(t *testing.T) {
	cat := extpackstest.StockCatalog(t)
	root := configlayout.FindModuleRoot()
	stockVocab := toolvocab.StockCatalog()
	if stockVocab == nil {
		t.Fatal("stock toolvocab catalog unavailable")
	}

	cells := []struct {
		name      string
		agentType string
		skill     string
		loadTools []string
	}{
		{
			name:      "web-researcher/research-current-information",
			agentType: "web-researcher",
			skill:     "research-current-information",
		},
		{
			name:      "coordinator-with-web-loaded/research-current-information",
			agentType: "",
			skill:     "research-current-information",
			loadTools: []string{"web_search", "fetch_url"},
		},
		{
			name:      "implementer/verify-a-change",
			agentType: "implementer",
			skill:     "verify-a-change",
		},
		{
			name:      "repo-researcher/investigate-code-history",
			agentType: "repo-researcher",
			skill:     "investigate-code-history",
		},
	}

	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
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
			sessions.WireSessionToolSources(mgr, rt, nil)
			mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
			mgr.Coordinator.Loading.SetSkillBodyRenderer(rt.Skills.RenderSkillBody)
			mgr.Coordinator.Loading.SetDecider(preloadCellDecider{skill: cell.skill, loadTools: cell.loadTools})
			mgr.Coordinator.Loading.SetWorkerBriefs(func(context.Context, string) (string, bool, error) {
				return "Perform the requested task with the offered tools.", true, nil
			})

			repoDir := t.TempDir()
			testutil.FailErr(t, "create .git dir", os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755))
			projects := project.NewSQLRegistry(st.DB())
			createdProject, err := projects.Create(t.Context(), project.CreateParams{
				Roots: []project.AttachRootParams{{Path: repoDir}},
			})
			testutil.FailErr(t, "create test project", err)
			mgr.SetProjectRegistry(projects)

			parent, err := st.Sessions.Create(t.Context(), api.CreateSessionRequest{
				Posture: api.SessionPostureBuild,
			}, createdProject.ID)
			testutil.FailErr(t, "create parent session", err)
			sess := parent
			in := promptinput.Input{
				Text:     "Perform the requested task with the offered tools.",
				TurnKind: turnkind.User,
			}
			if cell.agentType != "" {
				child, err := st.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{
					AgentType: cell.agentType,
				})
				testutil.FailErr(t, "create worker session", err)
				sess = child
				in.WorkerJobID = "job-cell-1"
				mgr.Coordinator.Loading.SetWorkers(preloadWorkerTasks{task: &api.WorkerTask{
					ID:              in.WorkerJobID,
					ParentSessionID: parent.ID,
					ChildSessionID:  child.ID,
					AgentType:       child.AgentType,
					Prompt:          "Perform the requested task with the offered tools.",
				}})
			}

			assembly, err := mgr.Runner.Preparation.Build(t.Context(), sess, sess.ID, in, "msg-open-1")
			testutil.FailErr(t, "Preparation.Build", err)

			reader := assembly.ToolCtx.Turn.Reader
			if !reader.Valid() {
				t.Fatalf("%s: Preparation.Build left ToolCtx.Turn.Reader invalid", cell.name)
			}
			preload := mgr.Coordinator.Loading.SkillPreload(sess.ID)
			if preload == nil || preload.Name != cell.skill {
				t.Fatalf("%s: preload = %+v, want skill %q", cell.name, preload, cell.skill)
			}

			held := reader.Held()
			requestable := reader.Requestable()
			if held["web_search"] || slices.Contains(requestable, "web_search") {
				if strings.Contains(preload.Body, "Search is not offered") {
					t.Errorf("%s: preloaded skill says search is not offered, but web_search is held=%t requestable=%t:\n%s",
						cell.name, held["web_search"], slices.Contains(requestable, "web_search"), preload.Body)
				}
			}
			if !held["web_search"] && slices.Contains(requestable, "web_search") && cell.skill == "research-current-information" {
				if !strings.Contains(preload.Body, `request_tools(need="web_search")`) {
					t.Errorf("%s: web_search is loadable via request_tools but skill did not say how to load it:\n%s", cell.name, preload.Body)
				}
			}
			if held["fetch_url"] || slices.Contains(requestable, "fetch_url") {
				if strings.Contains(preload.Body, "Fetching is not offered") {
					t.Errorf("%s: preloaded skill says fetching is not offered, but fetch_url is held=%t requestable=%t:\n%s",
						cell.name, held["fetch_url"], slices.Contains(requestable, "fetch_url"), preload.Body)
				}
			}
			if !held["fetch_url"] && slices.Contains(requestable, "fetch_url") && cell.skill == "research-current-information" {
				if !strings.Contains(preload.Body, `request_tools(need="fetch_url")`) {
					t.Errorf("%s: fetch_url is loadable via request_tools but skill did not say how to load it:\n%s", cell.name, preload.Body)
				}
			}
			if unheld := toolvocab.UnheldCalls(stockVocab, preload.Body, held, requestable); len(unheld) > 0 {
				t.Errorf("%s: preloaded skill tells reader to call unheld tools %+v:\n%s", cell.name, unheld, preload.Body)
			}
			if unreachable := toolvocab.UnreachableNames(stockVocab, preload.Body, reader.Reachable()); len(unreachable) > 0 {
				t.Errorf("%s: preloaded skill names unreachable tools/programs %v:\n%s", cell.name, unreachable, preload.Body)
			}
		})
	}
}
