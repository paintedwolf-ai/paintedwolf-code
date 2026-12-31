package workers

import (
	"context"
	"errors"
	"slices"
	"sort"
	"strings"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

var implementDefaultAgents = []string{
	orchestration.ProfileImplementer,
	orchestration.ProfileRepoResearcher,
	orchestration.ProfilePathExplorer,
	orchestration.ProfileCodeReviewer,
}

func TestWorkerLegToolsMatchListForPrompt(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithDecider(decide.Absent{}))
	dir := t.TempDir()
	sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create session", err)
	policy := h.Sessions.Manager.Coordinator.Guards.Policy()
	builder := h.Workers.ContextLoader
	watches := watch.NewStore(h.Store.DB(), nil, watch.ProjectRootAuthority(h.Store.DB()))

	for _, agentType := range implementDefaultAgents {
		t.Run(agentType, func(t *testing.T) {
			child, err := h.Sessions.Manager.Workers.SpawnChild(t.Context(), sess.ID, api.SpawnChildRequest{
				AgentType: agentType,
				Prompt:    "survey",
			})
			testutil.FailErr(t, "SpawnChild", err)
			prof, err := h.AgentRegistry.Get(agentType)
			testutil.FailErr(t, "agents.Get", err)
			// skills_read follows the profile's skill catalog, which the explore
			// leg test checks against the offered request; compare the rest.
			var schema []string
			listed, err := policy.ListForPrompt(t.Context(), child, prof.ToolProfile)
			testutil.FailErr(t, "list tools", err)
			for _, name := range wiring.SortedToolNamesFromMeta(listed) {
				if name != "skills_read" {
					schema = append(schema, name)
				}
			}
			if !slices.Contains(schema, "watch") || !slices.Contains(schema, "watch_control") {
				t.Fatalf("worker catalog must retain both Watch tools: %v", schema)
			}
			idle := slices.DeleteFunc(slices.Clone(schema), func(name string) bool { return name == "watch_control" })
			if (agentType == orchestration.ProfileImplementer || agentType == orchestration.ProfilePathExplorer) && !slices.Contains(idle, "command") {
				t.Fatalf("%s LegTools missing command: %v", agentType, idle)
			}
			jobID := bindLegToolsJob(t, h, child, agentType, dir)
			jobCtx := workercontext.WithJob(t.Context(), jobID)
			checkLegTools := func(stage string, want []string) {
				t.Helper()
				leg, err := builder.BuildWorkerPromptContext(jobCtx, child.ID, child)
				testutil.FailErr(t, "build worker prompt context", err)
				got := slices.DeleteFunc(slices.Clone(leg.LegTools), func(name string) bool { return name == "skills_read" })
				sort.Strings(got)
				if !slices.Equal(got, want) {
					t.Fatalf("%s LegTools %v != want %v", stage, got, want)
				}
			}
			checkLegTools("idle", idle)
			owner := watch.ScopeOwner(child.ProjectID, child.ID, jobID)
			registered, err := watches.Register(t.Context(), watch.RegisterRequest{
				Owner:        owner,
				InvocationID: jobID,
				Conditions:   []awaitstore.Condition{{Kind: "process_done", Handles: []string{"cmd-1"}}},
			})
			testutil.FailErr(t, "register actionable worker watch", err)
			checkLegTools("live watch", schema)
			_, err = watches.Cancel(t.Context(), owner, registered.Handle)
			testutil.FailErr(t, "cancel worker watch", err)
			checkLegTools("canceled watch", idle)
		})
	}
}

// implementerLegToolsWant is the isolated implementation profile.
var implementerLegToolsWant = []string{
	"capture_page", "code_rewrite", "summarize", "survey_repo", "command", "command_output", "complete_leg", "fetch_url", "handoff_release", "handoff_release_all", "handoff_reserve", "held_result", "held_stop", "measure_page", "message_coordinator", "pack_board", "page_act", "page_close", "page_open", "page_snapshot", "python", "read_findings", "read_review", "recall", "record_finding", "render_view", "request_decision", "request_tools", "restore_version", "scan_compare", "scan_list", "scan_pack", "scan_query", "scan_summary", "secret_generate", "secret_list", "secret_revoke", "skills_read", "source_history", "terminal_close", "terminal_open", "terminal_read", "terminal_send", "terminal_snapshot", "verify", "view_image", "view_video", "wait", "watch", "watch_control", "web_search",
}

func TestImplementerLegToolsMatchImplementProfile(t *testing.T) {
	fixture := struct {
		AgentType    string
		ProfileID    string
		WantLegTools []string
	}{
		AgentType:    orchestration.ProfileImplementer,
		ProfileID:    "implement",
		WantLegTools: implementerLegToolsWant,
	}
	h := wiring.BuildForTest(t, wiring.WithDecider(decide.Absent{}))
	ctx := t.Context()
	dir := t.TempDir()
	parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create parent", err)
	child, err := h.Sessions.Manager.Workers.SpawnChild(ctx, parent.ID, api.SpawnChildRequest{
		AgentType: fixture.AgentType,
		Prompt:    "implement scaffold",
	})
	testutil.FailErr(t, "SpawnChild", err)
	policy := h.Sessions.Manager.Coordinator.Guards.Policy()
	listed, err := policy.ListForPrompt(ctx, child, fixture.ProfileID)
	testutil.FailErr(t, "list tools", err)
	schema := wiring.SortedToolNamesFromMeta(listed)
	want := append([]string(nil), fixture.WantLegTools...)
	sort.Strings(want)
	if !slices.Equal(schema, want) {
		t.Fatalf("schema %v != fixture want %v", schema, want)
	}
	jobID := bindLegToolsJob(t, h, child, fixture.AgentType, dir)
	legCtx := workercontext.WithJob(ctx, jobID)
	leg, err := h.Workers.ContextLoader.BuildWorkerPromptContext(legCtx, child.ID, child)
	testutil.FailErr(t, "BuildWorkerPromptContext", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	renderer := prompts.NewInjectRenderer(engine)
	reader, err := prompts.DeclaredReader(nil, fixture.ProfileID)
	testutil.FailErr(t, "DeclaredReader implement", err)
	block, err := inject.RenderWorkerLegInject(legCtx, renderer, reader, "sess-inject-test", leg)
	testutil.FailErr(t, "RenderWorkerLegInject", err)
	lines := strings.Split(block, "\n")
	for _, tool := range want {
		if got := slices.Contains(lines, "- "+tool); got != (tool != "watch_control") {
			t.Fatalf("idle leg inject offers %q = %t in %q", tool, got, block)
		}
	}
	if strings.Contains(block, "## Assignment tools (allowlisted)\n(none)") {
		t.Fatalf("assignment tools block must not show (none): %q", block)
	}
}

func bindLegToolsJob(t *testing.T, h *wiring.Harness, child *api.Session, agentType, dir string) string {
	t.Helper()
	mode := api.TaskScopeModeRead
	if agentType == orchestration.ProfileImplementer {
		mode = api.TaskScopeModeWrite
	}
	jobID, err := h.Workers.Queue.Enqueue(t.Context(), api.WorkerTask{
		ProjectID: child.ProjectID, ParentSessionID: child.ParentSessionID, ChildSessionID: child.ID,
		WorkspacePath: dir, AgentType: agentType, Scope: &api.TaskScope{Mode: mode, Paths: []string{"."}},
		Prompt: "Inspect the offered tools.", Brief: "Worker tool catalog fixture.",
	})
	testutil.FailErr(t, "bind worker tool catalog job", err)
	return jobID
}

type promptJobs struct {
	task  *api.WorkerTask
	err   error
	reads int
}

func (j *promptJobs) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	j.reads++
	return j.task, j.task != nil, j.err
}

func (j *promptJobs) Get(id string) (*api.WorkerTask, bool) {
	task, found, err := j.ReadTask(context.Background(), id)
	return task, found && err == nil
}

func TestWorkerPromptUsesOneJobObservation(t *testing.T) {
	h := wiring.BuildForTest(t, wiring.WithDecider(decide.Absent{}))
	dir := t.TempDir()
	parent, err := h.CreateHarnessSession(t, api.CreateSessionRequest{}, dir)
	testutil.FailErr(t, "create parent", err)
	m := h.Sessions.Manager
	child, err := m.Workers.SpawnChild(t.Context(), parent.ID, api.SpawnChildRequest{
		AgentType: orchestration.ProfileImplementer, Prompt: "implement scaffold",
	})
	testutil.FailErr(t, "create child", err)
	id := bindLegToolsJob(t, h, child, child.AgentType, dir)
	ctx := workercontext.WithJob(t.Context(), id)
	fault := errors.New("task storage unavailable")
	jobs := &promptJobs{err: fault}
	m.Workers.Workspaces.SetTasks(jobs)
	if _, err := m.ReaderFacts.Observe(ctx, child, child.AgentType); !errors.Is(err, workerworkspace.ErrTaskUnread) || !errors.Is(err, fault) || jobs.reads != 1 {
		t.Errorf("reader observations=%d err=%v", jobs.reads, err)
	}
	jobs.reads = 0
	if _, err := h.Workers.ContextLoader.BuildWorkerPromptContext(ctx, child.ID, child); !errors.Is(err, workerworkspace.ErrTaskUnread) || !errors.Is(err, fault) || jobs.reads != 1 {
		t.Errorf("leg observations=%d err=%v", jobs.reads, err)
	}
	jobs.reads = 0
	if _, err := m.Coordinator.Context.NextRequestReader(ctx, child, nil); !errors.Is(err, workerworkspace.ErrTaskUnread) || !errors.Is(err, fault) || jobs.reads != 1 {
		t.Errorf("request observations=%d err=%v", jobs.reads, err)
	}
	jobs.reads = 0
	if _, err := m.Coordinator.Loading.Begin(ctx, child, promptinput.Input{WorkerJobID: id}, nil, nil, "", "implement", ""); !errors.Is(err, workerworkspace.ErrTaskUnread) || !errors.Is(err, fault) || jobs.reads != 1 {
		t.Errorf("loading observations=%d err=%v", jobs.reads, err)
	}
	jobs.err, jobs.reads = nil, 0
	jobs.task = &api.WorkerTask{ID: id, ParentSessionID: parent.ID, ChildSessionID: child.ID, WorkspaceRoot: dir, Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}}
	obs, err := m.ReaderFacts.Observe(ctx, child, child.AgentType)
	testutil.FailErr(t, "observe repaired task", err)
	if jobs.reads != 1 || obs.BranchRoot != dir || !obs.OnWorkerBranch || !obs.PythonSource.OnBranch || obs.PythonSource.ReadOnly {
		t.Fatalf("repaired observations=%d branch=%q source=%+v", jobs.reads, obs.BranchRoot, obs.PythonSource)
	}
	jobs.reads = 0
	reader, err := m.Coordinator.Context.NextRequestReader(ctx, child, nil)
	testutil.FailErr(t, "project repaired request", err)
	if !reader.Valid() || jobs.reads != 1 {
		t.Fatalf("repaired request observations=%d valid=%t", jobs.reads, reader.Valid())
	}
}
