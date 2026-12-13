package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/config/configtest"
	"github.com/lycaon/lycaon/internal/app/configuration"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/providers"
	"github.com/lycaon/lycaon/internal/app/security"
	"github.com/lycaon/lycaon/internal/app/server"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workflows"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/mcp/mcptest"
	"github.com/lycaon/lycaon/internal/pricing"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testtool"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/oartest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowinputs "github.com/lycaon/lycaon/internal/workflow/inputs"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/promptcachesim"
)

func testBuildConfig(t *testing.T, configRoot string) configuration.Config {
	t.Helper()
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	configtest.Overlay(t, map[config.Rel]string{
		config.DistroMCP: "providers:\n  - id: svca\n    command: \"true\"\n    args: []\n    enabled: false\n",
	})
	return configuration.Config{
		DBPath:                    filepath.Join(t.TempDir(), "app-test.db"),
		ListenAddr:                "127.0.0.1:0",
		ConfigRoot:                configRoot,
		TestMCPConnector:          &mcptest.Connector{Tools: map[string][]*sdkmcp.Tool{"svca": {{Name: "do"}}}},
		TestMCPGlobalOverridePath: filepath.Join(t.TempDir(), "mcp-test.yaml"),
	}
}

func TestBuildFailsWithoutPostureRegistry(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	configtest.Overlay(t, map[config.Rel]string{config.SessionPostures: "postures: []\n"})

	cfg := testBuildConfig(t, t.TempDir())
	if _, err := Build(t.Context(), cfg); err == nil {
		t.Fatal("expected Build to fail on a posture registry declaring no postures")
	}
}

// A failed build releases what it acquired, so the next boot on the same
// store and device configuration succeeds.
func TestBuildFailureReleasesInstanceResources(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph three times")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	t.Run("failing", func(t *testing.T) {
		// An empty posture catalog fails after instance resources are acquired.
		configtest.Overlay(t, map[config.Rel]string{config.SessionPostures: "postures: []\n"})
		for attempt := 1; attempt <= 2; attempt++ {
			if _, err := Build(t.Context(), cfg); err == nil {
				t.Fatalf("attempt %d: expected Build to fail", attempt)
			}
		}
	})
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build after failed builds", err)
	testutil.FailErr(t, "close", app.Close())
}

func TestBuildFailsOnForbiddenBundledRule(t *testing.T) {
	testutil.SkipIfShort(t, "full app.Build with shipped config tree")
	badRule := `rules:
  - id: forbidden-rule
    when:
      test_evidence_passed: true
    then:
      deny:
        code: X
        message: y
`
	configtest.Overlay(t, map[config.Rel]string{
		config.PostureRulesDir.Join("forbidden-contract-test.yaml"): badRule,
	})

	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	cfg := testBuildConfig(t, t.TempDir())
	_, err := Build(t.Context(), cfg)
	if err == nil {
		t.Fatal("expected Build to fail vocabulary validation")
	}
	if !strings.Contains(err.Error(), "vocabulary") && !strings.Contains(err.Error(), "evidence_passed") {
		t.Fatalf("error = %v", err)
	}
}

func TestBuildSucceedsWithoutMockOrProviders(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph with shipped config")
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("FIREWORKS_API_KEY", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build failed", err)
	t.Cleanup(func() { _ = app.Close() })
}

func TestBuildWithSeparateStoreDirectorySupportsWorkers(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph with shipped config")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "Build failed", err)
	t.Cleanup(func() { _ = app.Close() })

	if app.Server == nil || app.DB == nil || app.Sessions == nil || app.Workflows == nil {
		t.Fatalf("ServeApp = %+v", app)
	}
	projectDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, projectDir)
	jobID, err := app.Workers.Queue.Enqueue(t.Context(), wire.WorkerTask{
		Prompt: "fixture", Brief: "fixture", ProjectID: testdbseed.DefaultProjectID,
		WorkspacePath: projectDir, Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
	})
	testutil.FailErr(t, "enqueue worker", err)
	_, err = app.Workers.Queue.ClaimNext(t.Context(), worker.ClaimRequest{
		ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "store-root-test", ExecutionTarget: wire.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "claim worker", err)
	job, err := app.Workers.Queue.Branches.ClaimWorkerBranch(t.Context(), jobID)
	testutil.FailErr(t, "claim worker branch under active store", err)
	rel, err := filepath.Rel(filepath.Dir(cfg.DBPath), job.WorkspaceRoot)
	testutil.FailErr(t, "resolve branch against active store", err)
	if !filepath.IsLocal(rel) || !strings.HasPrefix(filepath.ToSlash(rel), "worker-branches/") {
		t.Fatalf("worker branch %q is outside store root %q", job.WorkspaceRoot, filepath.Dir(cfg.DBPath))
	}
}

func TestBuildPreservesExplicitSessionLimits(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph with shipped config")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	limits := settings.DefaultSessionLimits()
	enabled := false
	limits.CoordinatorLoop = &enabled
	cfg.TestSessionLimits = &limits
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build with explicit session limits", err)
	t.Cleanup(func() { _ = app.Close() })
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, t.TempDir())
	sess, err := app.Sessions.Manager.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, wire.SessionPostureBuild)
	testutil.FailErr(t, "create session with explicit limits", err)
	allowed, reason, err := app.CoordinatorRuntime.CoordinatorLoop().Admission.ShouldLoopWake(t.Context(), sess.ID, anchor.PhaseAdvanced)
	testutil.FailErr(t, "evaluate workflow phase wake", err)
	if allowed || reason != "feature_disabled" {
		t.Fatalf("workflow wake allowed=%v reason=%q; explicit disabled loop was replaced by live settings", allowed, reason)
	}
}

func TestBuildStopsWhenShutdownArrivesDuringStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cfg := testBuildConfig(t, t.TempDir())
	cfg.TestChangeDebounce = time.Hour
	app, err := Build(ctx, cfg)
	if !errors.Is(err, context.Canceled) || app != nil {
		t.Fatalf("Build = %v, %v; want no app and the cancellation", app, err)
	}
	if !strings.Contains(err.Error(), "startup interrupted before observability") {
		t.Fatalf("error = %v, want the step it stopped before", err)
	}
}

func closeBuiltHostWithoutServing(t *testing.T) weak.Pointer[session.Host] {
	t.Helper()
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build without serving", err)
	host := app.Sessions.Manager
	testutil.FailErr(t, "close without serving", app.Close())
	if host.Runner.Settlement.Disposition(true) != wire.SessionIdleDispositionInterrupted {
		t.Fatal("Close did not mark the host as shutting down")
	}
	return weak.Make(host)
}

func TestBuildCloseWithoutServeReleasesSessionHost(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	host := closeBuiltHostWithoutServing(t)
	runtime.GC()
	if host.Value() != nil {
		t.Fatal("Close without Serve retained the session host")
	}
}

func closeBuiltHostWithArmedWait(t *testing.T) weak.Pointer[session.Host] {
	t.Helper()
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build with armed wait", err)
	projectDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, projectDir)
	sess, err := sessionstore.NewSQL(app.DB).Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create waiting session", err)
	host := app.Sessions.Manager
	waits := host.Coordinator.Runtime.CoordinatorLoop().Waits
	waits.EnterSleep(t.Context(), sess.ID, time.Now().Add(time.Hour), "fixture", []loopwake.WaitTrigger{loopwake.WaitTriggerTimer}, nil, loopwake.SleepMoverHost)
	if !waits.IsSleeping(sess.ID) {
		t.Fatal("coordinator wait was not armed before Close")
	}
	triggers := waits.Triggers(sess.ID)
	if len(triggers) != 1 || triggers[0] != loopwake.WaitTriggerTimer {
		t.Fatalf("armed wait triggers = %v, want timer", triggers)
	}
	testutil.FailErr(t, "close with armed wait", app.Close())
	return weak.Make(host)
}

func TestBuildCloseReleasesHostWithArmedCoordinatorWait(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	host := closeBuiltHostWithArmedWait(t)
	runtime.GC()
	if host.Value() != nil {
		t.Fatal("Close retained the host through its armed coordinator timer")
	}
}

func closeBuiltHostWithSourceWatch(t *testing.T) weak.Pointer[session.Host] {
	t.Helper()
	app, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build with source watch", err)
	root := t.TempDir()
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, root)
	_, exists := app.Server.Sources.Watch.EnsureSourceWatch(t.Context(), testdbseed.DefaultProjectID)
	if !exists || !repochange.Coverage(root).Watching {
		t.Fatal("fixture did not bind a live project watch before Close")
	}
	host := app.Sessions.Manager
	testutil.FailErr(t, "close with source watch", app.Close())
	return weak.Make(host)
}

func TestBuildCloseReleasesHostWithProjectSourceWatch(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	host := closeBuiltHostWithSourceWatch(t)
	runtime.GC()
	if host.Value() != nil {
		t.Fatal("Close retained the host through its project source watch")
	}
}

func TestBuildClosePreservesNewerProjectSourceWatch(t *testing.T) {
	testutil.SkipIfShort(t, "assembles two app graphs")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	root := t.TempDir()
	old, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build old watch owner", err)
	t.Cleanup(func() { _ = old.Close() })
	testdbseed.InsertProjectRoot(t, old.DB, testdbseed.DefaultProjectID, root)
	old.Server.Sources.Watch.EnsureSourceWatch(t.Context(), testdbseed.DefaultProjectID)
	current, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "build current watch owner", err)
	t.Cleanup(func() { _ = current.Close() })
	testdbseed.InsertProjectRoot(t, current.DB, testdbseed.DefaultProjectID, root)
	current.Server.Sources.Watch.EnsureSourceWatch(t.Context(), testdbseed.DefaultProjectID)
	if !repochange.Coverage(root).Watching {
		t.Fatal("fixture did not start shared physical stream")
	}
	testutil.FailErr(t, "close replaced app", old.Close())
	if !repochange.Coverage(root).Watching {
		t.Fatal("old app closed current app's physical stream")
	}
	testutil.FailErr(t, "close final app", current.Close())
	if repochange.Coverage(root).Watching {
		t.Fatal("final app left its physical stream alive")
	}
}

func TestQuietRoundsReadsQueueProgressAndPendingApprovals(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph with shipped config")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	app, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "build app", err)
	t.Cleanup(func() { _ = app.Close() })

	store, ok := app.DB.(*db.Store)
	if !ok {
		t.Fatalf("app.DB = %T, want *db.Store", app.DB)
	}
	projectDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, store, testdbseed.DefaultProjectID, projectDir)
	child, err := sessionstore.NewSQL(app.DB).Sessions.Create(t.Context(), wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID, Posture: wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create child session", err)

	jobID, err := app.Workers.Queue.Enqueue(t.Context(), wire.WorkerTask{
		Prompt: "fixture", Brief: "fixture", ProjectID: testdbseed.DefaultProjectID,
		ChildSessionID: child.ID, WorkspacePath: projectDir,
	})
	testutil.FailErr(t, "enqueue worker", err)

	quietBuilder := &serveBuilder{
		storage:       persistence.Runtime{Database: store},
		workerRuntime: app.Workers,
		sessions:      app.Sessions,
		worker:        workerCoordination{cfg: worker.DefaultWorkersConfig()},
	}
	quiet := quietBuilder.quietRounds()
	blocked := quietBuilder.blockedPrerequisites()
	blockedList, err := blocked.List(t.Context())
	testutil.FailErr(t, "list blocked prerequisites", err)
	if len(blockedList) != 0 {
		t.Fatalf("blocked prerequisites = %+v, want empty", blockedList)
	}

	jobs, err := quiet.Jobs(t.Context())
	testutil.FailErr(t, "list quiet candidate jobs", err)
	if len(jobs) != 1 || jobs[0].ID != jobID {
		t.Fatalf("quiet jobs = %+v, want %s", jobs, jobID)
	}
	if quiet.Waiting(t.Context(), &jobs[0]) {
		t.Fatal("expected unblocked job not to report waiting")
	}
	if !quiet.PauseEnded(t.Context(), "run-none").IsZero() {
		t.Fatal("expected zero pause-ended timestamp for unknown run")
	}
	emptyProgress, err := quiet.Progress(t.Context(), child.ID)
	testutil.FailErr(t, "empty turn progress", err)
	if !emptyProgress.IsZero() {
		t.Fatalf("empty progress = %v, want zero", emptyProgress)
	}

	stamp := time.Date(2026, 11, 14, 15, 30, 0, 0, time.UTC)
	rawStamp := timelayout.Format(stamp)
	testutil.FailErr(t, "insert turn", db.New(store).InsertTurn(t.Context(), db.InsertTurnParams{
		ID: "turn-1", SessionID: child.ID, ProjectID: testdbseed.DefaultProjectID,
		Origin: "user", InputJson: "{}", CreatedAt: rawStamp, UpdatedAt: rawStamp, ProgressedAt: rawStamp,
	}))
	gotProgress, err := quiet.Progress(t.Context(), child.ID)
	testutil.FailErr(t, "recorded turn progress", err)
	if !gotProgress.Equal(stamp) {
		t.Fatalf("turn progress = %v, want %v", gotProgress, stamp)
	}
	if quiet.AwaitingApproval(t.Context(), child.ID) {
		t.Fatal("expected no pending approval on fresh session")
	}

	parentSess, err := sessionstore.NewSQL(app.DB).Sessions.Create(t.Context(), wire.CreateSessionRequest{
		ProjectID: testdbseed.DefaultProjectID, Posture: wire.SessionPostureBuild,
	}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	workerChild, err := sessionstore.NewSQL(app.DB).Sessions.CreateChild(t.Context(), parentSess, wire.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker child", err)
	coordActor := workerrecords.Actor{SessionID: parentSess.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parentSess.ID}
	_, err = app.Boards.WorkerRecords.CreateWorker(t.Context(), coordActor, workerrecords.Op{ID: "cw-1"}, workerrecords.WorkerSpec{
		Name: "auth-fixer", AgentType: "implementer", ScopeMode: "write", Charter: wire.WorkerTaskCharter{Goal: "Fix auth"}, ChildSessionID: workerChild.ID,
	})
	testutil.FailErr(t, "create worker record", err)
	rendered, err := composeWorkerTaskAssignment(
		t.Context(),
		persistence.Runtime{Database: store, Sessions: sessionstore.NewSQL(store)},
		app.Workflows,
		nil,
		app.Boards,
		app.Workers,
		app.Sessions.Manager.Workers,
		tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: parentSess.ID, ProjectID: testdbseed.DefaultProjectID},
			Source:   tools.InvocationSource{ActiveRootID: "r1", Roots: []projectroot.RootRef{{ID: "r1", Path: projectDir, IsPrimary: true}}},
		},
		"implementer",
		wire.WorkerTaskCharter{Goal: "Fix auth"},
		&wire.WorkerTask{ID: jobID, ChildSessionID: workerChild.ID, Prompt: "check middleware", Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite}},
	)
	testutil.FailErr(t, "compose worker assignment", err)
	if !strings.Contains(rendered, "auth-fixer") || !strings.Contains(rendered, "check middleware") {
		t.Fatalf("rendered assignment missing worker or prompt: %s", rendered)
	}
}

func TestWireSecretCapabilitiesChecksVariableAvailability(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	database := testdbfixture.Open(t, "wire-secrets.db")
	testdbseed.InsertSession(t, database, "wire-chat", testdbseed.DefaultProjectID)

	asks := &workflowinputs.Asks{}
	b := &serveBuilder{
		security: security.New(t.Context(), database, sessionstore.NewSQL(database), nil, nil),
		execution: execution.Runtime{
			Host: &toolhost.Runtime{
				Registry: tools.NewDefaultRegistry(),
				Executor: &toolexecution.Executor{Secrets: &toolexecution.Secrets{}},
			},
		},
		workflows: &workflows.Runtime{
			Manager: &workflow.RunManager{Asks: asks},
		},
	}
	testutil.FailErr(t, "wireSecretCapabilities", b.wireSecretCapabilities())
	if asks.SecretVariableCheck == nil {
		t.Fatal("expected SecretVariableCheck to be wired")
	}
	if _, _, ok, err := asks.SecretVariableCheck(t.Context(), testdbseed.DefaultProjectID, "wire-chat", "chat", "NEW_API_KEY"); err != nil || !ok {
		t.Fatalf("available var = (%v, %v), want (true, nil)", ok, err)
	}
	if reason, holder, ok, err := asks.SecretVariableCheck(t.Context(), testdbseed.DefaultProjectID, "wire-chat", "chat", "PATH"); err != nil || ok || reason == "" || holder == "" {
		t.Fatalf("reserved var = (reason=%q holder=%q ok=%v err=%v)", reason, holder, ok, err)
	}
}

func TestWireCacheRefreshProductionStartup(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	database := testdbfixture.Open(t, "wire-cache-refresh.db")
	svc, err := llm.NewService(t.Context(), nil, nil)
	testutil.FailErr(t, "new llm service", err)
	t.Cleanup(func() { closeServiceBounded(t, svc) })

	tracker := cost.NewSQLTracker(database, cost.NoopPricer{})
	coordRT := &coordinator.Runtime{}
	b := &serveBuilder{
		startup:   startupBootstrap{ctx: t.Context()},
		storage:   persistence.Runtime{Database: database, Sessions: sessionstore.NewSQL(database)},
		providers: providers.Runtime{Service: svc, Costs: tracker},
		server:    server.Runtime{Coordinator: coordRT},
	}
	b.wireCacheRefresh()
	if svc.CacheRefresh == nil {
		t.Fatal("expected wireCacheRefresh to attach live Service.CacheRefresh")
	}
	// Verify shutdown drains cleanly.
	testutil.FailErr(t, "close llm service with cache refresh", svc.Close(context.Background()))
}

type fixedTestPricer struct{}

func (fixedTestPricer) EstimateCost(_, _ string, usage cost.TokenUsage) (cost.CostEstimate, error) {
	in := 0.003    // $3/M -> 3000 nano/tok
	out := 0.015   // $15/M
	read := 0.0003 // $0.30/M -> 300 nano/tok
	w5m := 0.00375 // $3.75/M -> 3750 nano/tok
	w1h := 0.006   // $6.00/M -> 6000 nano/tok
	rate := pricing.Rate{
		InputPer1K:        &in,
		OutputPer1K:       &out,
		CacheReadPer1K:    &read,
		CacheWritePer1K:   &w5m,
		CacheWrite1HPer1K: &w1h,
	}
	return cost.ApplyRate(rate, usage), nil
}

func (fixedTestPricer) NoCharge(string, string) bool { return false }

type mutableTestLimits struct {
	mu  sync.Mutex
	lim settings.SessionLimits
}

func (m *mutableTestLimits) Effective(context.Context, *wire.Session) settings.SessionLimits {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lim
}

func TestCacheRefreshHeadroomGuardConcurrencyAndFailClosed(t *testing.T) {
	database := testdbfixture.Open(t, "headroom-guard.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := sessionstore.NewSQL(database)
	rootSess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root session", err)
	childA, err := st.Sessions.CreateChild(t.Context(), rootSess, wire.SpawnChildRequest{AgentType: "worker"})
	testutil.FailErr(t, "create child A", err)
	childB, err := st.Sessions.CreateChild(t.Context(), rootSess, wire.SpawnChildRequest{AgentType: "worker"})
	testutil.FailErr(t, "create child B", err)

	tracker := cost.NewSQLTracker(database, fixedTestPricer{})
	lim := &mutableTestLimits{lim: settings.SessionLimits{
		SpendCeilingEnabled:    true,
		SessionSpendCeilingUSD: 1.00, // 1_000_000_000 nano-USD
	}}
	guard := newCacheRefreshHeadroomGuard(st.Sessions, lim, tracker)

	// 1. Concurrent sibling leases at a shared root: $0.60 + $0.60 > $1.00.
	relA, okA := guard.ReserveHeadroom(childA.ID, 600_000_000)
	if !okA {
		t.Fatal("expected first sibling reservation ($0.60 <= $1.00) to succeed")
	}
	if _, okB := guard.ReserveHeadroom(childB.ID, 600_000_000); okB {
		t.Fatal("expected concurrent sibling reservation at shared root ($1.20 > $1.00) to be refused")
	}

	// 2. Settlement between read and reservation: record $0.50 settled spend on childA
	// (rolled up to shared root) BEFORE releasing relA, then childB tries $0.60.
	// Serialized under guard.mu, childB sees $0.50 settled spend and is refused ($1.10 > $1.00).
	settledCost := int64(500_000_000)
	testutil.FailErr(t, "record settled usage", tracker.RecordUsage(t.Context(), cost.UsageEvent{
		ID:               "call-settle-1",
		CallCount:        1,
		SessionID:        childA.ID,
		ParentSessionID:  rootSess.ID,
		ProviderID:       "anthropic",
		Model:            "claude-sonnet-4-6",
		PromptTokens:     1000,
		EstimatedNanoUSD: &settledCost,
		Caller:           modelcall.DispatchPurposeRefresh,
		UsageSource:      cost.UsageFromProvider,
	}))
	relA()
	if _, okB := guard.ReserveHeadroom(childB.ID, 600_000_000); okB {
		t.Fatal("expected post-settlement reservation ($0.50 settled + $0.60 > $1.00) to be refused")
	}
	rootSum, err := tracker.Summary(t.Context(), wire.CostScopeSession, rootSess.ID, "")
	testutil.FailErr(t, "root spend summary after refresh settlement", err)
	if rootSum.EstimatedNanoUsd != settledCost || rootSum.Workers.TaskCount != 0 ||
		rootSum.Summarizer.EstimatedNanoUsd != 0 ||
		rootSum.CacheRefresh == nil || rootSum.CacheRefresh.EstimatedNanoUsd != settledCost ||
		rootSum.Coordinator.EstimatedNanoUsd+rootSum.Workers.EstimatedNanoUsd+
			rootSum.Summarizer.EstimatedNanoUsd+rootSum.CacheRefresh.EstimatedNanoUsd != rootSum.EstimatedNanoUsd {
		t.Fatalf("unexpected root summary after child refresh settlement: %+v", rootSum)
	}
	// Smaller reservation ($0.40) fits ($0.50 + $0.40 <= $1.00).
	relB, okB := guard.ReserveHeadroom(childB.ID, 400_000_000)
	if !okB {
		t.Fatal("expected $0.40 reservation within remaining $0.50 headroom to succeed")
	}
	relB()

	// 3. Lowering the ceiling while waiting refuses further reservations.
	lim.mu.Lock()
	lim.lim.SessionSpendCeilingUSD = 0.50
	lim.mu.Unlock()
	if _, okLower := guard.ReserveHeadroom(childB.ID, 100_000_000); okLower {
		t.Fatal("expected lowered ceiling ($0.50 already spent) to refuse reservation")
	}

	// 4. Missing session / root / limits evidence fails closed when ceiling is configured.
	if _, okMissing := guard.ReserveHeadroom("nonexistent-session", 1); okMissing {
		t.Fatal("missing session evidence must fail closed")
	}
	nilLimitsGuard := newCacheRefreshHeadroomGuard(st.Sessions, nil, tracker)
	if _, okNilLim := nilLimitsGuard.ReserveHeadroom(childA.ID, 1); okNilLim {
		t.Fatal("missing limits evidence must fail closed")
	}
	lim.mu.Lock()
	lim.lim.SessionSpendCeilingUSD = 0
	lim.mu.Unlock()
	if _, okZeroCeil := guard.ReserveHeadroom(childA.ID, 1); okZeroCeil {
		t.Fatal("enabled ceiling with zero USD limit must fail closed")
	}
}

func TestAppCacheRefreshScopeInvalidatesOnModelSwitchAndTranscriptEdit(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	database := testdbfixture.Open(t, "scope-live-state.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := sessionstore.NewSQL(database)
	sess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "set initial model", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
		s.ProviderID = "anthropic-live"
		s.Model = "claude-sonnet-4-6"
	}))
	testutil.FailErr(t, "append initial message", st.Transcript.AppendMessages(t.Context(), sess.ID, wire.Message{
		ID: "msg-1", Role: wire.MessageRoleUser, Content: "initial prompt",
	}))

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}

	var refreshSends atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var raw struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(body, &raw)
		if raw.MaxTokens == 0 {
			refreshSends.Add(1)
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_live", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
			"content": []map[string]any{{"type": "text", "text": "ok"}}, "stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens": 0, "output_tokens": 0,
				"cache_read_input_tokens": 0, "cache_creation_input_tokens": 10000,
				"cache_creation": map[string]any{"ephemeral_1h_input_tokens": 4000, "ephemeral_5m_input_tokens": 6000},
			},
		})
	}))
	defer srv.Close()

	svc, err := llm.NewService(t.Context(), nil, nil)
	testutil.FailErr(t, "new llm service", err)
	t.Cleanup(func() { closeServiceBounded(t, svc) })
	testutil.FailErr(t, "put catalog entry", svc.Catalog.Put(llm.ProviderEntry{
		ID: "anthropic-live", Kind: "anthropic", BaseURL: srv.URL,
	}))
	testutil.FailErr(t, "reload catalog", svc.Catalog.Reload())
	ap := anthropic.New("anthropic-live", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
	t.Cleanup(ap.CloseIdleConnections)
	testutil.FailErr(t, "register anthropic-live", svc.Registry.Register(ap))
	svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))

	tracker := cost.NewSQLTracker(database, fixedTestPricer{})
	lim := settings.DefaultSessionLimits()
	lim.SpendCeilingEnabled = false
	sessMgr := session.NewHost(st, session.Models{Provider: svc, Limits: lim, Cost: tracker}, nil)
	coordRT := &coordinator.Runtime{}

	b := &serveBuilder{
		startup:   startupBootstrap{ctx: t.Context()},
		storage:   persistence.Runtime{Database: database, Sessions: st},
		providers: providers.Runtime{Service: svc, Costs: tracker},
		sessions:  &sessions.Runtime{Manager: sessMgr},
		server:    server.Runtime{Coordinator: coordRT},
	}
	b.wireCacheRefreshWithClock(clk, make(chan time.Time))

	fg := svc.WrapForegroundProvider(ap)
	thinkOff := false
	req := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: sess.ID, AgentType: "coordinator", Purpose: "turn"},
		Messages: []wire.Message{
			{ID: "sys", Role: wire.MessageRoleSystem, Content: strings.Repeat("standing ", 600), PromptCacheBreakpoint: wire.PromptCacheTierStanding},
			{ID: "h1", Role: wire.MessageRoleUser, Content: strings.Repeat("history ", 400), PromptCacheBreakpoint: wire.PromptCacheTierHistory},
		},
	}

	// Subcase A: Same-session model switch while parked invalidates scope -> 0 sends.
	if _, err := fg.Complete(t.Context(), req); err != nil {
		t.Fatalf("foreground complete A: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sess.ID, AgentID: "coordinator", LeaseID: "L-model-switch",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer A")
	}
	testutil.FailErr(t, "switch session model", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
		s.Model = "claude-opus-4-6"
	}))
	clk.Advance(4*time.Minute + 35*time.Second)
	outA := svc.CacheRefresh.Step(t.Context(), sess.ID, "coordinator")
	if !outA.Suppressed || outA.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("same-session model switch must invalidate parked scope with 0 sends, got out=%+v sends=%d", outA, refreshSends.Load())
	}

	// Subcase B: Transcript edit while parked invalidates scope -> 0 sends.
	testutil.FailErr(t, "restore session model", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
		s.Model = "claude-sonnet-4-6"
	}))
	if _, err := fg.Complete(t.Context(), req); err != nil {
		t.Fatalf("foreground complete B: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sess.ID, AgentID: "coordinator", LeaseID: "L-tx-edit",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer B")
	}
	_, err = st.Transcript.UpdateMessage(t.Context(), sess.ID, "msg-1", wire.Message{
		ID: "msg-1", Role: wire.MessageRoleUser, Content: "EDITED prompt while parked",
	})
	testutil.FailErr(t, "edit transcript message", err)
	clk.Advance(4*time.Minute + 35*time.Second)
	outB := svc.CacheRefresh.Step(t.Context(), sess.ID, "coordinator")
	if !outB.Suppressed || outB.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("transcript edit while parked must invalidate scope with 0 sends, got out=%+v sends=%d", outB, refreshSends.Load())
	}

	// Subcase C: PatchLiveProjection on an origin row while parked with NO active
	// compaction view MUST invalidate scope with 0 sends (even though seq is unchanged).
	if _, err := fg.Complete(t.Context(), req); err != nil {
		t.Fatalf("foreground complete C-patch: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sess.ID, AgentID: "coordinator", LeaseID: "L-patch-live",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer C-patch")
	}
	testutil.FailErr(t, "patch live projection with no compaction view", st.Transcript.PatchLiveProjection(
		t.Context(), sess.ID, "msg-1", "PATCHED live projection while parked", nil,
	))
	clk.Advance(4*time.Minute + 35*time.Second)
	outPatch := svc.CacheRefresh.Step(t.Context(), sess.ID, "coordinator")
	if !outPatch.Suppressed || outPatch.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("PatchLiveProjection while parked (no compaction view) must invalidate scope with 0 sends, got out=%+v sends=%d", outPatch, refreshSends.Load())
	}

	// Subcase D: Compaction generation increment while parked invalidates scope -> 0 sends.
	if _, err := fg.Complete(t.Context(), req); err != nil {
		t.Fatalf("foreground complete C: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sess.ID, AgentID: "coordinator", LeaseID: "L-compaction",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer C")
	}
	testutil.FailErr(t, "bump compaction generation", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
		s.CompactionGeneration++
	}))
	clk.Advance(4*time.Minute + 35*time.Second)
	outC := svc.CacheRefresh.Step(t.Context(), sess.ID, "coordinator")
	if !outC.Suppressed || outC.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("compaction generation change while parked must invalidate scope with 0 sends, got out=%+v sends=%d", outC, refreshSends.Load())
	}

	// Subcase E: Truncating origin prefix while parked invalidates scope -> 0 sends.
	if _, err := fg.Complete(t.Context(), req); err != nil {
		t.Fatalf("foreground complete D: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sess.ID, AgentID: "coordinator", LeaseID: "L-truncate",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer D")
	}
	_, err = database.ExecContext(t.Context(), "DELETE FROM messages WHERE session_id = ? AND id = ?", sess.ID, "msg-1")
	testutil.FailErr(t, "truncate origin prefix", err)
	clk.Advance(4*time.Minute + 35*time.Second)
	outD := svc.CacheRefresh.Step(t.Context(), sess.ID, "coordinator")
	if !outD.Suppressed || outD.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("origin prefix truncation while parked must invalidate scope with 0 sends, got out=%+v sends=%d", outD, refreshSends.Load())
	}

	// Subcase F: Screening policy revision change (SetOutboundSecretScreen WITHOUT
	// ResetPlanes) MUST invalidate parked scope via Scope.Policy srev with 0 sends.
	if _, err := fg.Complete(t.Context(), req); err != nil {
		t.Fatalf("foreground complete F-screen: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sess.ID, AgentID: "coordinator", LeaseID: "L-screen-policy",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer F-screen")
	}
	svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	clk.Advance(4*time.Minute + 35*time.Second)
	outScreenPolicy := svc.CacheRefresh.Step(t.Context(), sess.ID, "coordinator")
	if !outScreenPolicy.Suppressed || outScreenPolicy.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("screening policy revision change while parked must invalidate scope with 0 sends, got out=%+v sends=%d", outScreenPolicy, refreshSends.Load())
	}

	// Subcase G: Policy/route reset (ResetPlanes) while parked fails closed with 0 sends
	// and never rebaselines.
	if _, err := fg.Complete(t.Context(), req); err != nil {
		t.Fatalf("foreground complete G: %v", err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sess.ID, AgentID: "coordinator", LeaseID: "L-policy-reset",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer G")
	}
	svc.ResetPlanes()
	clk.Advance(4*time.Minute + 35*time.Second)
	outPolicy := svc.CacheRefresh.Step(t.Context(), sess.ID, "coordinator")
	if !outPolicy.Suppressed || refreshSends.Load() != 0 {
		t.Fatalf("policy reset while parked must suppress refresh with 0 sends, got out=%+v sends=%d", outPolicy, refreshSends.Load())
	}

	// Subcase H: Unpinned/lost origin proof fails closed (never rebaselines).
	unpinnedScope := svc.LiveScope(sess.ID, "coordinator")
	if unpinnedScope.OriginPinned {
		t.Fatal("expected LiveScope without transcript pin to have OriginPinned=false")
	}
	if _, err := st.Transcript.PrefixRevision(t.Context(), "", sessionstore.PrefixRevisionQuery{BoundOrd: 1}); err == nil {
		t.Fatal("empty sessionID must fail closed on PrefixRevision proof")
	}
}

func TestAppCacheRefreshEndToEndParkRefreshAndWarmForegroundRead(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	database := testdbfixture.Open(t, "app-e2e-refresh.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := sessionstore.NewSQL(database)
	sess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "bind session model", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
		s.ProviderID = "anthropic-e2e"
		s.Model = "claude-sonnet-4-6"
	}))

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	prof := promptcachesim.ResolveProfile(policy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("pc12-e2e", func(s string) int { return max(1, len(s)/4) })

	var refreshHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var raw struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(body, &raw)
		isRefresh := raw.MaxTokens == 0
		if isRefresh {
			refreshHits.Add(1)
		}
		parsed, err := promptcachesim.ParseAnthropicRequest(body, prof, counter, promptcachesim.ParseOptions{})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		res, err := sim.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-e2e", Model: "claude-sonnet-4-6"},
			Counter:   counter,
			Parsed:    parsed,
			IsRefresh: isRefresh,
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		write1H := res.Bins.WriteByTTL[time.Hour]
		writeTotal := res.Bins.TotalWrites()
		content := []map[string]any{{"type": "text", "text": "ok"}}
		if isRefresh {
			content = nil
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_e2e", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
			"content": content, "stop_reason": "end_turn",
			"usage": map[string]any{
				"input_tokens":                res.Bins.Uncached,
				"output_tokens":               0,
				"cache_read_input_tokens":     res.Bins.Read,
				"cache_creation_input_tokens": writeTotal,
				"cache_creation": map[string]any{
					"ephemeral_1h_input_tokens": write1H,
					"ephemeral_5m_input_tokens": writeTotal - write1H,
				},
			},
		})
	}))
	defer srv.Close()

	svc, err := llm.NewService(t.Context(), nil, nil)
	testutil.FailErr(t, "new llm service", err)
	t.Cleanup(func() { closeServiceBounded(t, svc) })
	testutil.FailErr(t, "put catalog entry", svc.Catalog.Put(llm.ProviderEntry{
		ID: "anthropic-e2e", Kind: "anthropic", BaseURL: srv.URL,
	}))
	testutil.FailErr(t, "reload catalog", svc.Catalog.Reload())
	ap := anthropic.New("anthropic-e2e", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
	t.Cleanup(ap.CloseIdleConnections)
	testutil.FailErr(t, "register anthropic-e2e", svc.Registry.Register(ap))
	svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))

	tracker := cost.NewSQLTracker(database, fixedTestPricer{})
	lim := settings.DefaultSessionLimits()
	lim.SpendCeilingEnabled = true
	lim.SessionSpendCeilingUSD = 10.00
	sessMgr := session.NewHost(st, session.Models{Provider: svc, Limits: lim, Cost: tracker}, nil)
	coordRT := &coordinator.Runtime{}
	coordRT.CoordinatorLoop().Subscriptions.SetWaitStore(&awaitstore.Store{DB: database})

	tickCh := make(chan time.Time, 2)
	b := &serveBuilder{
		startup:   startupBootstrap{ctx: t.Context()},
		storage:   persistence.Runtime{Database: database, Sessions: st},
		providers: providers.Runtime{Service: svc, Costs: tracker},
		sessions:  &sessions.Runtime{Manager: sessMgr},
		server:    server.Runtime{Coordinator: coordRT},
	}
	b.wireCacheRefreshWithClock(clk, tickCh)

	fg, err := svc.Registry.Get("anthropic-e2e")
	testutil.FailErr(t, "get foreground decorated provider from registry", err)

	thinkOff := false
	standingText := strings.Repeat("standing policy block for app e2e test. ", 300)
	historyText := strings.Repeat("history checkpoint block for app e2e test. ", 220)

	// Persist the initial user turn message in the real SQLite transcript BEFORE turn 1
	// so the origin prefix has a durable transcript ordinal (Ord=1).
	testutil.FailErr(t, "append user prompt message", st.Transcript.AppendMessages(t.Context(), sess.ID, wire.Message{
		ID: "h1", Role: wire.MessageRoleUser, Content: historyText,
	}))
	persisted, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read persisted user message", err)
	if len(persisted) != 1 || persisted[0].Ord <= 0 {
		t.Fatalf("expected 1 persisted message with positive Ord, got %+v", persisted)
	}
	originOrd := persisted[0].Ord

	req1 := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: sess.ID, AgentType: "coordinator", Purpose: "turn"},
		Messages: []wire.Message{
			{ID: "sys", Role: wire.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: wire.PromptCacheTierStanding},
			{ID: "h1", Ord: originOrd, Role: wire.MessageRoleUser, Content: historyText, PromptCacheBreakpoint: wire.PromptCacheTierHistory},
		},
	}
	c1, err := fg.Complete(t.Context(), req1)
	testutil.FailErr(t, "foreground turn 1", err)
	if c1.Usage.CacheCreationInputTokens == 0 || c1.Usage.CacheCreation1HInputTokens == 0 {
		t.Fatalf("expected 1h + 5m cache writes on turn 1, got %+v", c1.Usage)
	}

	// Simulate the real coordinator tool turn persisting the assistant tool-call
	// message AFTER foreground turn 1 returns and BEFORE durable park. This is an
	// authorized suffix append (Ord > originOrd) and MUST NOT invalidate the parked prefix.
	testutil.FailErr(t, "append assistant tool-call message before park", st.Transcript.AppendMessages(t.Context(), sess.ID, wire.Message{
		ID:      "a1",
		Role:    wire.MessageRoleAssistant,
		Content: c1.Content,
		ToolCalls: []wire.ToolCall{{
			ID:   "tc-e2e-1",
			Name: "command",
			Args: map[string]any{"cmd": "go test ./..."},
		}},
	}))

	// Park via real loopwake ProgramParking (durable host-managed wait).
	parking := loopwake.ProgramParking{Subscriptions: coordRT.CoordinatorLoop().Subscriptions}
	parked, err := parking.ParkProgram(t.Context(), tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "tc-e2e-1", Agent: "coordinator",
		},
	}, tools.ProgramPark{
		ProgramID: "prog-e2e", Reason: "running long test suite",
		Claim:     func() bool { return true },
		Interrupt: func(context.Context) string { return "interrupted" },
	})
	testutil.FailErr(t, "park program", err)
	if !svc.CacheRefresh.HasActivePark(sess.ID, "coordinator") {
		t.Fatal("expected app-wired loopwake park to arm CacheRefresh active park")
	}

	// Advance clock to due window and trigger background scheduler tick.
	clk.Advance(4*time.Minute + 35*time.Second)
	tickCh <- clk.Now()
	waitForBounded(t, 10*time.Second, "scheduled app-wired refresh completes", func() bool {
		return refreshHits.Load() == 1
	})
	// Wait briefly for SQLite ledger settlement to commit.
	waitForBounded(t, 10*time.Second, "SQLite ledger records refresh receipt", func() bool {
		sum, sumErr := tracker.Summary(t.Context(), wire.CostScopeSession, sess.ID, "")
		return sumErr == nil && sum.EstimatedNanoUsd > 0 && sum.TokenTotals.CacheRead > 0
	})

	// Advance past original 5m TTL (total 7m35s) and settle park + run foreground turn 2.
	clk.Advance(3 * time.Minute)
	parked.Settle(t.Context(), "done", nil)

	req2 := req1
	req2.Messages = []wire.Message{
		{ID: "sys", Role: wire.MessageRoleSystem, Content: standingText, PromptCacheBreakpoint: wire.PromptCacheTierStanding},
		{ID: "h1", Role: wire.MessageRoleUser, Content: historyText},
		{ID: "a1", Role: wire.MessageRoleAssistant, Content: c1.Content},
		{ID: "u2", Role: wire.MessageRoleUser, Content: "resumed after park", PromptCacheBreakpoint: wire.PromptCacheTierHistory},
	}
	c2, err := fg.Complete(t.Context(), req2)
	testutil.FailErr(t, "foreground warm resume", err)
	if c2.Usage.CacheReadInputTokens < c1.Usage.CacheCreationInputTokens {
		t.Fatalf("expected warm foreground cache read >= %d after app-driven refresh, got %+v", c1.Usage.CacheCreationInputTokens, c2.Usage)
	}
}

func TestAppCoordinatorParkedToolRefreshAndAssembledResume(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	database := testdbfixture.Open(t, "coord-parked-resume.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := sessionstore.NewSQL(database)
	sess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	sim := promptcachesim.NewSimulator(clk)
	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	prof := promptcachesim.ResolveProfile(policy, promptcachesim.GrammarAnthropicMessages, "claude-sonnet-4-6")
	counter := promptcachesim.NewFixtureCounter("pc12-coord-resume", func(s string) int { return max(1, len(s)) })

	var wireMu sync.Mutex
	var fgBodies [][]byte
	var fgReads []int
	var fgWrites []int
	var refreshHits atomic.Int32
	var fgTurnSeq atomic.Int32
	turn2Done := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var raw struct {
			MaxTokens int  `json:"max_tokens"`
			Stream    bool `json:"stream"`
		}
		_ = json.Unmarshal(body, &raw)
		isRefresh := raw.MaxTokens == 0
		parsed, err := promptcachesim.ParseAnthropicRequest(body, prof, counter, promptcachesim.ParseOptions{})
		if err != nil {
			http.Error(w, "parse: "+err.Error(), http.StatusBadRequest)
			return
		}
		res, err := sim.Simulate(promptcachesim.SimRequest{
			Profile:   prof,
			Namespace: promptcachesim.Namespace{RouteID: "anthropic-coord", Model: "claude-sonnet-4-6"},
			Counter:   counter,
			Parsed:    parsed,
			IsRefresh: isRefresh,
		})
		if err != nil {
			http.Error(w, "sim: "+err.Error(), http.StatusBadRequest)
			return
		}
		write1H := res.Bins.WriteByTTL[time.Hour]
		writeTotal := res.Bins.TotalWrites()
		if isRefresh {
			refreshHits.Add(1)
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg_refresh", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
				"content": nil, "stop_reason": "end_turn",
				"usage": map[string]any{
					"input_tokens":                res.Bins.Uncached,
					"output_tokens":               0,
					"cache_read_input_tokens":     res.Bins.Read,
					"cache_creation_input_tokens": writeTotal,
					"cache_creation": map[string]any{
						"ephemeral_1h_input_tokens": write1H,
						"ephemeral_5m_input_tokens": writeTotal - write1H,
					},
				},
			})
			return
		}

		turnNum := fgTurnSeq.Add(1)
		wireMu.Lock()
		fgBodies = append(fgBodies, append([]byte(nil), body...))
		fgReads = append(fgReads, res.Bins.Read)
		fgWrites = append(fgWrites, writeTotal)
		wireMu.Unlock()

		usageObj := map[string]any{
			"input_tokens":                res.Bins.Uncached,
			"output_tokens":               0,
			"cache_read_input_tokens":     res.Bins.Read,
			"cache_creation_input_tokens": writeTotal,
			"cache_creation": map[string]any{
				"ephemeral_1h_input_tokens": write1H,
				"ephemeral_5m_input_tokens": writeTotal - write1H,
			},
		}
		if raw.Stream {
			w.Header().Set("content-type", "text/event-stream")
			msgStart, _ := json.Marshal(map[string]any{
				"type": "message_start",
				"message": map[string]any{
					"id": fmt.Sprintf("msg_fg_%d", turnNum), "type": "message", "role": "assistant",
					"model": "claude-sonnet-4-6", "usage": usageObj,
				},
			})
			_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", msgStart)
			if turnNum == 1 {
				_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tc-park-1\",\"name\":\"command\",\"input\":{}}}\n\n")
				_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"go test ./...\\\",\\\"until_complete\\\":true}\"}}\n\n")
				_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
				_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":12}}\n\n")
			} else {
				_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
				_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"All 42 tests passed.\"}}\n\n")
				_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
				_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":8}}\n\n")
			}
			_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		} else {
			w.Header().Set("content-type", "application/json")
			if turnNum == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "msg_fg_1", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
					"content":     []map[string]any{{"type": "tool_use", "id": "tc-park-1", "name": "command", "input": map[string]any{"command": "go test ./...", "until_complete": true}}},
					"stop_reason": "tool_use", "usage": usageObj,
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id": "msg_fg_2", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
					"content":     []map[string]any{{"type": "text", "text": "All 42 tests passed."}},
					"stop_reason": "end_turn", "usage": usageObj,
				})
			}
		}
		if turnNum == 2 {
			select {
			case <-turn2Done:
			default:
				close(turn2Done)
			}
		}
	}))
	defer srv.Close()

	svc, err := llm.NewService(t.Context(), nil, nil)
	testutil.FailErr(t, "new llm service", err)
	t.Cleanup(func() { closeServiceBounded(t, svc) })
	testutil.FailErr(t, "put catalog entry", svc.Catalog.Put(llm.ProviderEntry{
		ID: "anthropic-coord", Kind: "anthropic", BaseURL: srv.URL,
	}))
	testutil.FailErr(t, "reload catalog", svc.Catalog.Reload())
	ap := anthropic.New("anthropic-coord", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
	t.Cleanup(ap.CloseIdleConnections)
	testutil.FailErr(t, "register anthropic-coord", svc.Registry.Register(ap))
	svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	thinkOff := false
	testutil.FailErr(t, "put global policy", svc.Policy.PutGlobal(llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "anthropic-coord", Model: "claude-sonnet-4-6"},
		ThinkingOverrides: []modelcall.ThinkingOverride{{
			ProviderID: "anthropic-coord", Model: "claude-sonnet-4-6", Enabled: &thinkOff,
		}},
	}))

	tracker := cost.NewSQLTracker(database, fixedTestPricer{})
	lim := settings.DefaultSessionLimits()
	lim.SpendCeilingEnabled = true
	lim.SessionSpendCeilingUSD = 10.00

	toolReg := tools.NewDefaultRegistry()
	var parkedMu sync.Mutex
	var parkedHandle tools.ParkedProgram
	var loopRef *loopwake.LoopEngine
	testutil.FailErr(t, "register contracted command tool", toolReg.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		p, parkErr := loopwake.ProgramParking{Subscriptions: loopRef.Subscriptions}.ParkProgram(ctx, tc, tools.ProgramPark{
			ProgramID: "prog-slow-build",
			Reason:    "running build suite",
			Claim:     func() bool { return true },
			Interrupt: func(context.Context) string { return "interrupted" },
		})
		if parkErr != nil {
			return "", parkErr
		}
		parkedMu.Lock()
		parkedHandle = p
		parkedMu.Unlock()
		parkedJSON, marshalErr := json.Marshal(map[string]any{
			"program_id": "prog-slow-build",
			"state":      "parked",
			"reason":     "running build suite",
			"lease_id":   p.LeaseID(),
		})
		if marshalErr != nil {
			return "", marshalErr
		}
		return string(parkedJSON), nil
	}))

	sessMgr := session.NewHost(st, session.Models{Provider: svc, Limits: lim, Cost: tracker}, toolReg)
	oartest.InstallCloseoutPolicy(t, sessMgr)
	sessMgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: toolReg})
	loopRef = sessMgr.Coordinator.Runtime.CoordinatorLoop()
	loopRef.Subscriptions.SetWaitStore(&awaitstore.Store{DB: database})
	t.Cleanup(func() { loopRef.ForgetSession(context.Background(), sess.ID) })

	tickCh := make(chan time.Time, 2)
	b := &serveBuilder{
		startup:   startupBootstrap{ctx: t.Context()},
		storage:   persistence.Runtime{Database: database, Sessions: st},
		providers: providers.Runtime{Service: svc, Costs: tracker},
		sessions:  &sessions.Runtime{Manager: sessMgr},
		server:    server.Runtime{Coordinator: sessMgr.Coordinator.Runtime},
	}
	b.wireCacheRefreshWithClock(clk, tickCh)

	// 1. Real coordinator submission: Turn 1 emits tool_use command -> parks on ProgramParking.
	userPrompt := "Please run the full build suite. " + strings.Repeat("context detail ", 180)
	_, err = sessMgr.Submissions.Prompt(t.Context(), sess.ID, userPrompt)
	testutil.FailErr(t, "coordinator turn 1 submission", err)

	parkedMu.Lock()
	parked := parkedHandle
	parkedMu.Unlock()
	if parked == nil {
		t.Fatal("expected command tool to park via ProgramParking")
	}

	// 2. While parked past 4m35s, trigger background cache refresh via scheduler tick.
	clk.Advance(4*time.Minute + 35*time.Second)
	tickCh <- clk.Now()
	waitForBounded(t, 10*time.Second, "background cache refresh fires while parked", func() bool {
		return refreshHits.Load() == 1
	})
	waitForBounded(t, 10*time.Second, "SQLite llm_calls records cache_refresh receipt", func() bool {
		var cnt int
		_ = database.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM llm_calls WHERE session_id = ? AND caller = ? AND completion_tokens = 0 AND estimated_nano_usd > 0`,
			sess.ID, modelcall.DispatchPurposeRefresh,
		).Scan(&cnt)
		return cnt == 1
	})

	// 3. Advance clock another 3m (total 7m35s > original 5m TTL!) and settle parked tool.
	// Coordinator MUST automatically resume and assemble Turn 2 from persisted session history.
	clk.Advance(3 * time.Minute)
	parked.Settle(t.Context(), "build passed: 42 tests green", nil)
	select {
	case <-turn2Done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for automatic coordinator resume after parked tool settlement")
	}
	waitCtx, cancelWait := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancelWait()
	loopRef.Turns.WaitForAsyncTurns(waitCtx)
	if waitCtx.Err() != nil {
		buf := make([]byte, 64*1024)
		n := runtime.Stack(buf, true)
		t.Fatalf("WaitForAsyncTurns required forced cancellation (%v); stacks:\n%s", waitCtx.Err(), buf[:n])
	}

	// 4a. Inspect actual resumed Turn 2 wire payload: paired tool_use + tool_result, no extra assistant turn.
	wireMu.Lock()
	if len(fgBodies) != 2 {
		wireMu.Unlock()
		t.Fatalf("expected 2 foreground wire sends (turn 1 + resumed turn 2), got %d", len(fgBodies))
	}
	turn1Write := fgWrites[0]
	turn2Body := fgBodies[1]
	turn2Read := fgReads[1]
	wireMu.Unlock()

	var wirePayload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	testutil.FailErr(t, "decode turn 2 wire payload", json.Unmarshal(turn2Body, &wirePayload))
	wireAssistantCount := 0
	foundToolUse := false
	foundToolResult := false
	foundSettlementInWire := strings.Contains(string(turn2Body), "build passed: 42 tests green")
	for _, m := range wirePayload.Messages {
		if m.Role == "assistant" {
			wireAssistantCount++
		}
		blocks, _ := m.Content.([]any)
		for _, rawBlock := range blocks {
			blk, _ := rawBlock.(map[string]any)
			if blk["type"] == "tool_use" && blk["id"] == "tc-park-1" && blk["name"] == "command" {
				foundToolUse = true
			}
			if blk["type"] == "tool_result" && blk["tool_use_id"] == "tc-park-1" {
				if contentStr, _ := json.Marshal(blk["content"]); strings.Contains(string(contentStr), "parked") || strings.Contains(string(contentStr), "build passed: 42 tests green") {
					foundToolResult = true
				}
			}
		}
	}
	if !foundToolUse || !foundToolResult || !foundSettlementInWire {
		t.Fatalf("resumed turn 2 wire payload missing paired tool_use/tool_result or settlement: foundToolUse=%v foundToolResult=%v foundSettlement=%v body=%s",
			foundToolUse, foundToolResult, foundSettlementInWire, string(turn2Body))
	}
	if wireAssistantCount != 1 {
		t.Fatalf("resumed turn 2 wire payload should have exactly 1 prior assistant message (no refresh turn), got %d", wireAssistantCount)
	}

	// 4b. Inspect persisted SQLite session history: exact 2 assistant turns (no extra refresh assistant turn)
	// and persisted settlement payload present (not an immediate empty normal completion).
	persistedMsgs, err := st.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read persisted session history", err)
	persistedAssistantCount := 0
	foundPersistedSettlement := false
	for _, m := range persistedMsgs {
		if m.Role == wire.MessageRoleAssistant {
			persistedAssistantCount++
		}
		if strings.Contains(m.Content, "build passed: 42 tests green") ||
			(m.ToolResult != nil && strings.Contains(m.ToolResult.Content, "build passed: 42 tests green")) {
			foundPersistedSettlement = true
		}
	}
	if persistedAssistantCount != 2 {
		t.Fatalf("expected exactly 2 persisted assistant messages (turn 1 tool_use + turn 2 final reply), got %d", persistedAssistantCount)
	}
	if !foundPersistedSettlement {
		t.Fatalf("expected persisted session history to contain settlement payload, got %+v", persistedMsgs)
	}

	// 4c. Cost ledger attribution: exactly 1 cache_refresh charge distinguished from foreground charges.
	var refreshChargeCount, fgChargeCount int
	testutil.FailErr(t, "count refresh charges", database.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM llm_calls WHERE session_id = ? AND caller = ? AND completion_tokens = 0`,
		sess.ID, modelcall.DispatchPurposeRefresh,
	).Scan(&refreshChargeCount))
	testutil.FailErr(t, "count foreground charges", database.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM llm_calls WHERE session_id = ? AND caller != ?`,
		sess.ID, modelcall.DispatchPurposeRefresh,
	).Scan(&fgChargeCount))
	if refreshChargeCount != 1 || fgChargeCount < 2 {
		t.Fatalf("unexpected ledger attribution: refreshCharges=%d (want 1) fgCharges=%d (want >=2)", refreshChargeCount, fgChargeCount)
	}

	// 4d. Warm history read past original 5m TTL (at 7m35s!).
	if turn1Write <= 0 || turn2Read < turn1Write {
		t.Fatalf("expected warm resumed history read >= turn 1 cache write (%d) past original 5m TTL, got turn2Read=%d", turn1Write, turn2Read)
	}
}

func closeServiceBounded(t *testing.T, svc *llm.Service) {
	t.Helper()
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.Close(closeCtx); err != nil {
		buf := make([]byte, 64*1024)
		n := runtime.Stack(buf, true)
		t.Errorf("svc.Close failed: %v\nstacks:\n%s", err, buf[:n])
	}
}

func waitForBounded(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 64*1024)
			n := runtime.Stack(buf, true)
			t.Fatalf("timed out after %v waiting for %s\nstacks:\n%s", timeout, desc, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}
