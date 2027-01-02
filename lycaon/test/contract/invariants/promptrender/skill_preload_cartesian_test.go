package promptrender

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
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
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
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
	stock, err := LoadStock(t.Context())
	testutil.FailErr(t, "LoadStock", err)
	root := configlayout.FindModuleRoot()
	stockVocab := toolvocab.StockCatalog()
	if stockVocab == nil {
		t.Fatal("stock toolvocab catalog unavailable")
	}

	rt, err := toolhost.NewRuntime(toolhost.RuntimeConfig{
		ConfigRoot: root,
		Catalog:    stock.Catalog,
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
	mgr.SetEffectiveCatalogDeps(root, stock.Catalog, nil)
	mgr.Catalog.SetCatalogViewCache(catalogview.NewCache(root, slog.Default()))
	agents := orchestration.NewMemoryAgentRegistry()
	testutil.FailErr(t, "load agent registry", orchestration.LoadRequiredAgentRegistry(t.Context(), agents))
	mgr.Profiles.SetAgentRegistry(agents)
	mgr.Coordinator.Guards.SetToolMetadata(rt.Executor.Metadata)
	sessions.WireSessionToolSources(mgr, rt, nil)
	mgr.Coordinator.Loading.SetSkillBodyRenderer(rt.Skills.RenderSkillBody)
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

	type recipient struct {
		name        string
		agentType   string
		toolProfile string
		loadTools   []string
	}
	recipients := []recipient{
		{name: "coordinator", agentType: "", toolProfile: prompts.CoordinatorProfileID},
		{name: "coordinator-with-web-loaded", agentType: "", toolProfile: prompts.CoordinatorProfileID, loadTools: []string{"web_search", "fetch_url"}},
	}
	profileByAgent := map[string]string{}
	var workerKinds []string
	for _, prof := range agents.List() {
		if prof.ID != prompts.CoordinatorProfileID {
			workerKinds = append(workerKinds, prof.ID)
			profileByAgent[prof.ID] = prof.ToolProfile
		}
	}
	sort.Strings(workerKinds)
	for _, kind := range workerKinds {
		recipients = append(recipients, recipient{name: kind, agentType: kind, toolProfile: profileByAgent[kind]})
	}

	preloadedPairs := 0
	for _, rec := range recipients {
		t.Run(rec.name, func(t *testing.T) {
			sess := parent
			in := promptinput.Input{
				Text:     "Perform the requested task with the offered tools.",
				TurnKind: turnkind.User,
			}
			if rec.agentType != "" {
				child, err := st.Sessions.CreateChild(t.Context(), parent, api.SpawnChildRequest{
					AgentType: rec.agentType,
				})
				testutil.FailErr(t, "create worker session", err)
				sess = child
				in.WorkerJobID = "job-" + rec.name
				mgr.Coordinator.Loading.SetWorkers(preloadWorkerTasks{task: &api.WorkerTask{
					ID:              in.WorkerJobID,
					ParentSessionID: parent.ID,
					ChildSessionID:  child.ID,
					AgentType:       child.AgentType,
					Prompt:          "Perform the requested task with the offered tools.",
				}})
			} else {
				mgr.Coordinator.Loading.SetWorkers(nil)
			}

			roster, _, err := mgr.Profiles.EffectiveSkillsForProfile(t.Context(), sess, rec.toolProfile, []string{repoDir})
			testutil.FailErr(t, "EffectiveSkillsForProfile", err)

			for idx, sk := range roster {
				if sk.Project {
					continue
				}
				mgr.Coordinator.Loading.SetLedger(turnload.NewLedger())
				mgr.Coordinator.Loading.SetDecider(preloadCellDecider{skill: sk.Name, loadTools: rec.loadTools})

				assembly, err := mgr.Runner.Preparation.Build(t.Context(), sess, sess.ID, in, fmt.Sprintf("msg-%s-%d", rec.name, idx))
				testutil.FailErr(t, "Preparation.Build/"+sk.Name, err)

				reader := assembly.ToolCtx.Turn.Reader
				if !reader.Valid() {
					t.Fatalf("%s/%s: Preparation.Build left ToolCtx.Turn.Reader invalid", rec.name, sk.Name)
				}
				preload := mgr.Coordinator.Loading.SkillPreload(sess.ID)
				if !toolvocab.SkillToolsOfferedForReader(sk, reader) {
					if preload != nil {
						t.Errorf("%s/%s: Preparation.Build preloaded ineligible skill %q", rec.name, sk.Name, preload.Name)
					}
					continue
				}
				if preload == nil || preload.Name != sk.Name {
					t.Fatalf("%s/%s: preload = %+v, want skill %q", rec.name, sk.Name, preload, sk.Name)
				}
				preloadedPairs++

				wantBody, err := rt.Skills.RenderSkillBody(t.Context(), assembly.ToolCtx, sk)
				testutil.FailErr(t, "RenderSkillBody/"+sk.Name, err)
				if preload.Body != wantBody {
					t.Errorf("%s/%s: Preparation.Build preloaded body differs from RenderSkillBody with turn reader\ngot:\n%s\nwant:\n%s",
						rec.name, sk.Name, preload.Body, wantBody)
				}

				held := reader.Held()
				requestable := reader.Requestable()
				if unheld := toolvocab.UnheldCalls(stockVocab, preload.Body, held, requestable); len(unheld) > 0 {
					t.Errorf("%s/%s: preloaded skill tells reader to call unheld tools %+v:\n%s", rec.name, sk.Name, unheld, preload.Body)
				}
				mints := reader.Mints()
				var unreachable []string
				for _, name := range toolvocab.UnreachableNames(stockVocab, preload.Body, reader.Reachable()) {
					if kind, ok := strings.CutSuffix(name, "#"); ok && kind != "" && mints[kind] {
						continue
					}
					unreachable = append(unreachable, name)
				}
				if len(unreachable) > 0 {
					t.Errorf("%s/%s: preloaded skill names unreachable tools/programs %v:\n%s", rec.name, sk.Name, unreachable, preload.Body)
				}
			}
		})
	}
	if preloadedPairs == 0 {
		t.Fatal("expected at least one eligible (recipient, skill) preload pair")
	}
}
