package app

import (
	"context"
	"database/sql"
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
	"github.com/lycaon/lycaon/internal/coordinator/kick"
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
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/profiles"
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
		AgentType: "implementer",
		Prompt:    "fixture", Brief: "fixture", ProjectID: testdbseed.DefaultProjectID,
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
	sess, err := app.Sessions.Store.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session with explicit limits", err)
	wake, err := app.CoordinatorRuntime.CoordinatorLoop().Nudges.Nudge(t.Context(), sess.ID, anchor.LegFinished, anchor.LegFinished, "leg", anchor.Envelope{}).Await(t.Context())
	testutil.FailErr(t, "await leg wake", err)
	if wake.State != wire.WakeStateDenied || wake.Reason != wire.WakeReasonLoopDisabled {
		t.Fatalf("leg wake = %+v; explicit disabled loop was replaced by live settings", wake)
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
	waits.EnterSleep(t.Context(), sess.ID, time.Now().Add(time.Hour), "fixture", []loopwake.WaitTrigger{loopwake.WaitTriggerTimer}, nil, loopwake.SleepMoverHost, loopwake.SleepHoldExplicitWait)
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
		AgentType: "implementer",
		Prompt:    "fixture", Brief: "fixture", ProjectID: testdbseed.DefaultProjectID,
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
	blockedList, err := blocked.List(t.Context(), db.WorkerPrerequisiteStatesParams{})
	testutil.FailErr(t, "list blocked prerequisites", err)
	if len(blockedList) != 0 {
		t.Fatalf("blocked prerequisites = %+v, want empty", blockedList)
	}

	jobs, err := quiet.Jobs(t.Context())
	testutil.FailErr(t, "list quiet candidate jobs", err)
	if len(jobs) != 1 || jobs[0].ID != jobID {
		t.Fatalf("quiet jobs = %+v, want %s", jobs, jobID)
	}
	if !wire.PrerequisitesReady(&jobs[0]) {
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

	// Exercise real pending child approval checkpoint suppression vs resolved/unrelated notification.
	runningJobID, err := app.Workers.Queue.Enqueue(t.Context(), wire.WorkerTask{
		AgentType: "implementer",
		Prompt:    "approval-gated work", Brief: "approval-gated work",
		ProjectID:       testdbseed.DefaultProjectID,
		ParentSessionID: parentSess.ID,
		ChildSessionID:  workerChild.ID,
		WorkspacePath:   projectDir,
	})
	testutil.FailErr(t, "enqueue parented running worker", err)
	_, err = store.ExecContext(t.Context(), `UPDATE worker_jobs SET status = 'running' WHERE id = ?`, runningJobID)
	testutil.FailErr(t, "mark parented worker running", err)
	_, err = store.ExecContext(t.Context(), `
		INSERT INTO checkpoints (id, session_id, project_id, kind, status, created_at)
		VALUES ('cp-quiet-child', ?, ?, 'tool_approval', 'pending', ?)`,
		workerChild.ID, testdbseed.DefaultProjectID, rawStamp)
	testutil.FailErr(t, "insert pending child approval checkpoint", err)
	if !quiet.AwaitingApproval(t.Context(), workerChild.ID) {
		t.Fatal("expected AwaitingApproval=true when child has pending approval checkpoint")
	}
	if quiet.AwaitingApproval(t.Context(), child.ID) {
		t.Fatal("expected unrelated child session not to be awaiting approval")
	}

	now := time.Now().UTC().Add(time.Minute)
	var notifiedParents []string
	quiet.Now = func() time.Time { return now }
	quiet.After = 2 * time.Minute
	quiet.Notify = func(_ context.Context, parentID string, _ kick.WorkerRoundNoticeFacts) error {
		notifiedParents = append(notifiedParents, parentID)
		return nil
	}
	quiet.Check(t.Context()) // prime start window
	now = now.Add(3 * time.Minute)
	quiet.Check(t.Context())
	if len(notifiedParents) != 0 {
		t.Fatalf("pending child approval failed to suppress quiet notice: got %v", notifiedParents)
	}

	_, err = store.ExecContext(t.Context(), `
		UPDATE checkpoints SET status = 'approved', resolved_at = ?, resolved_by = 'human', resolved_by_person_id = ?
		WHERE id = 'cp-quiet-child'`, timelayout.Format(now), testdbseed.OwnerID(t, app.DB))
	testutil.FailErr(t, "resolve child approval checkpoint", err)
	if quiet.AwaitingApproval(t.Context(), workerChild.ID) {
		t.Fatal("expected AwaitingApproval=false after checkpoint resolution")
	}
	now = now.Add(3 * time.Minute)
	quiet.Check(t.Context())
	if len(notifiedParents) != 1 || notifiedParents[0] != parentSess.ID {
		t.Fatalf("notified parents after approval resolution = %v, want [%s]", notifiedParents, parentSess.ID)
	}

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
		nil,
	)
	testutil.FailErr(t, "compose worker assignment", err)
	if !strings.Contains(rendered, "auth-fixer") || !strings.Contains(rendered, "check middleware") {
		t.Fatalf("rendered assignment missing worker or prompt: %s", rendered)
	}
}

// A pending worker is not reported as quiet while nobody can say whether it waits for another one.
func TestAWorkerWhosePrerequisiteCannotBeReadCountsAsWaiting(t *testing.T) {
	store := testdbfixture.Open(t, "quiet.db")
	database := &testdbfixture.FailOnce{Handle: store}
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	services := worker.NewSQLServices(database, 0)
	queue := services.Queue
	job := wire.WorkerTask{
		ParentSessionID: "parent", ProjectID: testdbseed.DefaultProjectID, AgentType: "path-explorer",
		Prompt: "fixture", Brief: "fixture", Scope: &wire.TaskScope{Mode: wire.TaskScopeModeRead},
	}
	producer, err := queue.Enqueue(t.Context(), job)
	testutil.FailErr(t, "enqueue the producer", err)
	consumer := job
	consumer.AfterWorkers = []string{producer}

	id, err := queue.Enqueue(t.Context(), consumer)
	testutil.FailErr(t, "enqueue consumer", err)
	waiting := func(task *wire.WorkerTask) bool { return !wire.PrerequisitesReady(task) }
	read := func() *wire.WorkerTask {
		task, found, err := services.Tasks.ReadTask(t.Context(), id)
		if err != nil || !found {
			t.Fatalf("consumer found=%v error=%v", found, err)
		}
		return task
	}
	initial := read()
	if !waiting(initial) {
		t.Fatal("a worker whose producer has not finished is not waiting")
	}
	claimed, err := queue.ClaimNext(t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "test", ExecutionTarget: wire.ExecutionTargetLocal})
	testutil.FailErr(t, "claim the producer", err)
	_, err = queue.Complete(t.Context(), claimed, wire.WorkerResult{Status: "complete", Summary: "done"})
	testutil.FailErr(t, "finish the producer", err)
	if !waiting(initial) || waiting(read()) {
		t.Fatal("waiting must follow the observed producer round")
	}
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET result_json='[]' WHERE id=?`, producer)
	testutil.FailErr(t, "damage producer", err)
	if !waiting(read()) {
		t.Fatal("a damaged producer was treated as ready")
	}
	database.During("FROM worker_jobs", 1, func() {
		if _, _, err := services.Tasks.ReadTask(t.Context(), id); !testdbfixture.IsArmedFailure(err) {
			t.Fatalf("failed consumer lookup = %v", err)
		}
	})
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
	svc, err := llm.NewService(t.Context(), nil, nil, nil, llm.UtilityCallsDefault)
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

func (m *mutableTestLimits) Effective(context.Context, *wire.Session) (settings.SessionLimits, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lim, nil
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
		Caller:           cost.CallerCacheRefresh,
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

func assertScopeInvalidationSubcase(
	t *testing.T,
	clk *promptcachesim.FakeClock,
	fg modelcall.Provider,
	svc *llm.Service,
	sessID, leaseID string,
	req modelcall.CompletionRequest,
	refreshSends *atomic.Int32,
	label string,
	mutate func(),
) {
	t.Helper()
	if _, err := fg.Complete(t.Context(), req); err != nil {
		t.Fatalf("foreground complete (%s): %v", label, err)
	}
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sessID, AgentID: "coordinator", LeaseID: leaseID,
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatalf("expected park transfer (%s)", label)
	}
	mutate()
	clk.Advance(4*time.Minute + 35*time.Second)
	out := svc.CacheRefresh.Step(t.Context(), sessID, "coordinator")
	if !out.Suppressed || out.Reason != "scope_changed" || refreshSends.Load() != 0 {
		t.Fatalf("%s must invalidate parked scope with 0 sends, got out=%+v sends=%d", label, out, refreshSends.Load())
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

	svc, err := llm.NewService(t.Context(), nil, nil, nil, llm.UtilityCallsDefault)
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

	assertScopeInvalidationSubcase(t, clk, fg, svc, sess.ID, "L-model-switch", req, &refreshSends, "same-session model switch", func() {
		testutil.FailErr(t, "switch session model", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
			s.Model = "claude-opus-4-6"
		}))
	})
	testutil.FailErr(t, "restore session model", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
		s.Model = "claude-sonnet-4-6"
	}))
	assertScopeInvalidationSubcase(t, clk, fg, svc, sess.ID, "L-tx-edit", req, &refreshSends, "transcript edit while parked", func() {
		_, uErr := st.Transcript.UpdateMessage(t.Context(), sess.ID, "msg-1", wire.Message{
			ID: "msg-1", Role: wire.MessageRoleUser, Content: "EDITED prompt while parked",
		})
		testutil.FailErr(t, "edit transcript message", uErr)
	})
	assertScopeInvalidationSubcase(t, clk, fg, svc, sess.ID, "L-compaction", req, &refreshSends, "compaction generation change while parked", func() {
		testutil.FailErr(t, "bump compaction generation", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
			s.CompactionGeneration++
		}))
	})
	assertScopeInvalidationSubcase(t, clk, fg, svc, sess.ID, "L-truncate", req, &refreshSends, "origin prefix truncation while parked", func() {
		_, dErr := database.ExecContext(t.Context(), "DELETE FROM messages WHERE session_id = ? AND id = ?", sess.ID, "msg-1")
		testutil.FailErr(t, "truncate origin prefix", dErr)
	})
	assertScopeInvalidationSubcase(t, clk, fg, svc, sess.ID, "L-screen-policy", req, &refreshSends, "screening policy revision change while parked", func() {
		svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	})

	// Subcase G: Policy/route reset (ResetPlanes) while parked fails closed with 0 sends.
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

type e2eSimRecorder struct {
	refreshHits   atomic.Int32
	lastServerErr atomic.Value
	reqDiagMu     sync.Mutex
	reqDiags      []string
}

func newE2EAnthropicSimServer(
	clk *promptcachesim.FakeClock,
	sim *promptcachesim.Simulator,
	prof promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
) (*httptest.Server, *e2eSimRecorder) {
	rec := &e2eSimRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var raw struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(body, &raw)
		isRefresh := raw.MaxTokens == 0
		if isRefresh {
			rec.refreshHits.Add(1)
		}
		parsed, err := promptcachesim.ParseAnthropicRequest(body, prof, counter, promptcachesim.ParseOptions{})
		if err != nil {
			rec.lastServerErr.Store("parse: " + err.Error())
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
			rec.lastServerErr.Store("sim: " + err.Error())
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rec.reqDiagMu.Lock()
		rec.reqDiags = append(rec.reqDiags, fmt.Sprintf("refresh=%v now=%s ctrl=%s pos=%d markers=%d read=%d write=%d intervals=%+v",
			isRefresh, clk.Now().Format(time.RFC3339), parsed.ControlsDigest[:8], len(parsed.Positions), len(parsed.Markers),
			res.Bins.Read, res.Bins.TotalWrites(), res.Intervals))
		rec.reqDiagMu.Unlock()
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
	return srv, rec
}

func formatLLMCallsDiag(ctx context.Context, database interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, sessID string) string {
	var rowDesc strings.Builder
	rows, qErr := database.QueryContext(ctx,
		`SELECT id, caller, status, prompt_tokens, cache_read_tokens, estimated_nano_usd, unpriced, unpriced_cache_tokens FROM llm_calls WHERE session_id = ?`,
		sessID,
	)
	if qErr != nil {
		return fmt.Sprintf("queryErr=%v", qErr)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, caller, status string
		var pt, cr, unp, unpc int
		var nano *int64
		_ = rows.Scan(&id, &caller, &status, &pt, &cr, &nano, &unp, &unpc)
		fmt.Fprintf(&rowDesc, "[id=%s caller=%s status=%s pt=%d cr=%d nano=%v unp=%d unpc=%d] ", id, caller, status, pt, cr, nano, unp, unpc)
	}
	if rErr := rows.Err(); rErr != nil {
		fmt.Fprintf(&rowDesc, "rowsErr=%v ", rErr)
	}
	return rowDesc.String()
}

func setupAppCacheRefreshStack(
	t *testing.T,
	database *db.Store,
	st *sessionstore.Repositories,
	clk *promptcachesim.FakeClock,
	tickCh chan time.Time,
	providerID, srvURL string,
	policy providerprofile.PromptCachePolicy,
	pricer cost.Pricer,
	lim settings.SessionLimits,
) (*llm.Service, *cost.SQLTracker, *coordinator.Runtime) {
	t.Helper()
	svc, err := llm.NewService(t.Context(), nil, nil, nil, llm.UtilityCallsDefault)
	testutil.FailErr(t, "new llm service", err)
	t.Cleanup(func() { closeServiceBounded(t, svc) })
	testutil.FailErr(t, "put catalog entry", svc.Catalog.Put(llm.ProviderEntry{
		ID: providerID, Kind: "anthropic", BaseURL: srvURL,
	}))
	testutil.FailErr(t, "reload catalog", svc.Catalog.Reload())
	ap := anthropic.New(providerID, srvURL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
	t.Cleanup(ap.CloseIdleConnections)
	testutil.FailErr(t, "register "+providerID, svc.Registry.Register(ap))
	svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))

	tracker := cost.NewSQLTracker(database, pricer)
	sessMgr := session.NewHost(st, session.Models{Provider: svc, Limits: lim, Cost: tracker}, nil)
	coordRT := &coordinator.Runtime{}
	coordRT.CoordinatorLoop().Subscriptions.SetWaitStore(&awaitstore.Store{DB: database})
	b := &serveBuilder{
		startup:   startupBootstrap{ctx: t.Context()},
		storage:   persistence.Runtime{Database: database, Sessions: st},
		providers: providers.Runtime{Service: svc, Costs: tracker},
		sessions:  &sessions.Runtime{Manager: sessMgr},
		server:    server.Runtime{Coordinator: coordRT},
	}
	b.wireCacheRefreshWithClock(clk, tickCh)
	return svc, tracker, coordRT
}

func TestAppCacheRefreshEndToEndParkRefreshAndWarmForegroundRead(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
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
	counter := promptcachesim.NewFixtureCounter("refresh-e2e", func(s string) int { return max(1, len(s)/4) })

	srv, rec := newE2EAnthropicSimServer(clk, sim, prof, counter)
	defer srv.Close()

	lim := settings.DefaultSessionLimits()
	lim.SpendCeilingEnabled = true
	lim.SessionSpendCeilingUSD = 10.00
	tickCh := make(chan time.Time, 2)
	svc, tracker, coordRT := setupAppCacheRefreshStack(t, database, st, clk, tickCh, "anthropic-e2e", srv.URL, policy, fixedTestPricer{}, lim)

	fg, err := svc.Registry.Get("anthropic-e2e")
	testutil.FailErr(t, "get foreground decorated provider from registry", err)

	thinkOff := false
	standingText := strings.Repeat("standing policy block for app e2e test. ", 300)
	historyText := strings.Repeat("history checkpoint block for app e2e test. ", 220)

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

	parking := loopwake.ProgramParking{Subscriptions: coordRT.CoordinatorLoop().Subscriptions}
	parked, err := parking.ParkProgram(t.Context(), tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID,
			ToolCallID: "tc-e2e-1", Agent: "coordinator",
		},
	}, tools.ProgramPark{
		ProgramID: "prog-e2e", Reason: "running long test suite",
		Claim: func() bool { return true },
		Interrupt: func(context.Context) tools.ProgramReceipt {
			return tools.ProgramReceipt{State: wire.CommandProgramStateInterrupted, Result: "interrupted"}
		},
	})
	testutil.FailErr(t, "park program", err)
	if !svc.CacheRefresh.HasActivePark(sess.ID, "coordinator") {
		t.Fatal("expected app-wired loopwake park to arm CacheRefresh active park")
	}

	clk.Advance(4*time.Minute + 35*time.Second)
	tickCh <- clk.Now()
	waitForBounded(t, 10*time.Second, "scheduled app-wired refresh completes", func() bool {
		return rec.refreshHits.Load() == 1
	})
	var settledSum wire.CostSummary
	waitForBounded(t, 10*time.Second, "SQLite ledger records refresh receipt", func() bool {
		sum, sumErr := tracker.Summary(t.Context(), wire.CostScopeSession, sess.ID, "")
		if sumErr == nil && sum.EstimatedNanoUsd > 0 && sum.TokenTotals.CacheRead > 0 {
			settledSum = sum
			return true
		}
		return false
	}, func() string {
		sum, sumErr := tracker.Summary(t.Context(), wire.CostScopeSession, sess.ID, "")
		rec.reqDiagMu.Lock()
		diags := strings.Join(rec.reqDiags, " || ")
		rec.reqDiagMu.Unlock()
		return fmt.Sprintf("serverErr=%v sumErr=%v sum=%+v llm_calls=%s reqs=[%s]",
			rec.lastServerErr.Load(), sumErr, sum, formatLLMCallsDiag(t.Context(), database, sess.ID), diags)
	})
	if settledSum.CacheRefresh == nil || settledSum.CacheRefresh.EstimatedNanoUsd <= 0 ||
		settledSum.CacheRefresh.TokenTotals.CacheRead <= 0 || settledSum.Summarizer.EstimatedNanoUsd != 0 ||
		settledSum.EstimateCoverage != wire.CostEstimateComplete {
		t.Fatalf("expected complete priced cache_refresh breakdown with 0 summarizer, got %+v", settledSum)
	}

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

type coordParkedSimState struct {
	wireMu         sync.Mutex
	fgBodies       [][]byte
	fgReads        []int
	fgWrites       []int
	fgWrites5M     []int
	fgMarkerCounts []int
	fgDiag         []string
	refreshHits    atomic.Int32
	fgTurnSeq      atomic.Int32
	turn3Done      chan struct{}
}

func newCoordinatorParkedSimServer(
	sim *promptcachesim.Simulator,
	prof promptcachesim.ResolvedProfile,
	counter promptcachesim.UnitCounter,
) (*httptest.Server, *coordParkedSimState) {
	st := &coordParkedSimState{turn3Done: make(chan struct{})}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/models") {
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":               "claude-sonnet-4-6",
					"display_name":     "Claude Sonnet 4.6",
					"max_tokens":       16384,
					"max_input_tokens": 200000,
					"capabilities": map[string]any{
						"thinking": map[string]any{
							"supported": true,
							"types": map[string]any{
								"adaptive": map[string]any{"supported": true},
								"enabled":  map[string]any{"supported": true},
							},
						},
					},
				}},
			})
			return
		}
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
			st.refreshHits.Add(1)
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
		if !raw.Stream {
			w.Header().Set("content-type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id": "msg_util", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
				"content":     []map[string]any{{"type": "text", "text": "Build suite run"}},
				"stop_reason": "end_turn",
				"usage": map[string]any{
					"input_tokens": 10, "output_tokens": 4,
					"cache_read_input_tokens": 0, "cache_creation_input_tokens": 0,
				},
			})
			return
		}
		turnNum := st.fgTurnSeq.Add(1)
		st.wireMu.Lock()
		st.fgBodies = append(st.fgBodies, append([]byte(nil), body...))
		st.fgReads = append(st.fgReads, res.Bins.Read)
		st.fgWrites = append(st.fgWrites, writeTotal)
		st.fgWrites5M = append(st.fgWrites5M, writeTotal-write1H)
		st.fgMarkerCounts = append(st.fgMarkerCounts, len(parsed.Markers))
		st.fgDiag = append(st.fgDiag, fmt.Sprintf("turn=%d stream=%v w1h=%d w5m=%d uncached=%d read=%d markers=%d intervals=%+v",
			turnNum, raw.Stream, write1H, writeTotal-write1H, res.Bins.Uncached, res.Bins.Read, len(parsed.Markers), res.Intervals))
		st.wireMu.Unlock()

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
		writeCoordParkedStreamResponse(w, turnNum, usageObj)
		if turnNum == 3 {
			select {
			case <-st.turn3Done:
			default:
				close(st.turn3Done)
			}
		}
	}))
	return srv, st
}

func writeCoordParkedStreamResponse(w http.ResponseWriter, turnNum int32, usageObj map[string]any) {
	w.Header().Set("content-type", "text/event-stream")
	msgStart, _ := json.Marshal(map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": fmt.Sprintf("msg_fg_%d", turnNum), "type": "message", "role": "assistant",
			"model": "claude-sonnet-4-6", "usage": usageObj,
		},
	})
	_, _ = fmt.Fprintf(w, "event: message_start\ndata: %s\n\n", msgStart)
	switch turnNum {
	case 1:
		replyText := "Repository layout reviewed. " + strings.Repeat("completed history context ", 140)
		deltaJSON, _ := json.Marshal(map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": replyText},
		})
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = fmt.Fprintf(w, "event: content_block_delta\ndata: %s\n\n", deltaJSON)
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":20}}\n\n")
	case 2:
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"tc-park-1\",\"name\":\"command\",\"input\":{}}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"command\\\":\\\"go test ./...\\\"}\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":12}}\n\n")
	default:
		_, _ = fmt.Fprint(w, "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"All 42 tests passed.\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":8}}\n\n")
	}
	_, _ = fmt.Fprint(w, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
}

func assertResumedTurn3WirePayload(t *testing.T, turn3Body []byte) {
	t.Helper()
	var wirePayload struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	testutil.FailErr(t, "decode turn 3 wire payload", json.Unmarshal(turn3Body, &wirePayload))
	wireAssistantCount := 0
	foundToolUse := false
	foundToolResult := false
	foundSettlementInWire := strings.Contains(string(turn3Body), "build passed: 42 tests green")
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
		t.Fatalf("resumed turn 3 wire payload missing paired tool_use/tool_result or settlement: foundToolUse=%v foundToolResult=%v foundSettlement=%v body=%s",
			foundToolUse, foundToolResult, foundSettlementInWire, string(turn3Body))
	}
	if wireAssistantCount != 2 {
		t.Fatalf("resumed turn 3 wire payload should have exactly 2 prior assistant messages (turn 1 + turn 2 tool_use, no refresh turn), got %d", wireAssistantCount)
	}
}

func assertStandingOnlyNegativeControl(t *testing.T, st *sessionstore.Repositories, svc *llm.Service) {
	t.Helper()
	standingOnlySess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create standing-only session", err)
	fgDirect, err := svc.Registry.Get("anthropic-coord")
	testutil.FailErr(t, "get foreground provider for standing-only control", err)
	_, err = fgDirect.Complete(t.Context(), modelcall.CompletionRequest{
		Model: "claude-sonnet-4-6",
		Debug: modelcall.RequestDebug{SessionID: standingOnlySess.ID, AgentType: "coordinator", Purpose: "turn"},
		Messages: []wire.Message{
			{ID: "sys-only", Role: wire.MessageRoleSystem, Content: strings.Repeat("standing only block ", 200), PromptCacheBreakpoint: wire.PromptCacheTierStanding},
			{ID: "u-only", Role: wire.MessageRoleUser, Content: "hello"},
		},
	})
	testutil.FailErr(t, "standing-only foreground turn", err)
	if svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: standingOnlySess.ID, AgentID: "coordinator", LeaseID: "L-standing-only",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("standing-only prefix (w5m == 0) must NOT arm cache-refresh park")
	}
	if svc.CacheRefresh.HasActivePark(standingOnlySess.ID, "coordinator") {
		t.Fatal("standing-only session must not have an active cache-refresh park")
	}
}

func setupCoordParkedHost(
	t *testing.T,
	database *db.Store,
	st *sessionstore.Repositories,
	svc *llm.Service,
	tracker *cost.SQLTracker,
	lim settings.SessionLimits,
	sessID string,
) (*session.Host, *loopwake.LoopEngine, func() tools.ParkedProgram) {
	t.Helper()
	toolReg := tools.NewDefaultRegistry()
	var parkedMu sync.Mutex
	var parkedHandle tools.ParkedProgram
	var loopRef *loopwake.LoopEngine
	testutil.FailErr(t, "register contracted command tool", toolReg.Register("command", func(ctx context.Context, _ map[string]any, tc tools.ToolContext) (string, error) {
		p, parkErr := loopwake.ProgramParking{Subscriptions: loopRef.Subscriptions}.ParkProgram(ctx, tc, tools.ProgramPark{
			ProgramID: "prog-slow-build", Reason: "running build suite",
			Claim: func() bool { return true }, Interrupt: func(context.Context) tools.ProgramReceipt {
				return tools.ProgramReceipt{State: wire.CommandProgramStateInterrupted, Result: "interrupted"}
			},
		})
		if parkErr != nil {
			return "", parkErr
		}
		parkedMu.Lock()
		parkedHandle = p
		parkedMu.Unlock()
		parkedJSON, marshalErr := json.Marshal(map[string]any{
			"program_id": "prog-slow-build", "state": "parked", "reason": "running build suite", "lease_id": p.LeaseID(),
		})
		if marshalErr != nil {
			return "", marshalErr
		}
		return string(parkedJSON), nil
	}))

	sessMgr := session.NewHost(st, session.Models{Provider: svc, Limits: lim, Cost: tracker}, toolReg)
	sessMgr.SetDataDir(t.TempDir())
	sessMgr.SetProjectRegistry(project.NewSQLRegistry(database))
	sessMgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}))
	testutil.FailErr(t, "install anchor registry", sessMgr.Coordinator.Guidance.InstallAnchorRegistry())
	oartest.InstallCloseoutPolicy(t, sessMgr)
	postures, err := profiles.LoadPostureRegistry()
	testutil.FailErr(t, "load posture registry", err)
	sessMgr.Profiles.SetPostureRegistry(postures)
	sessMgr.Coordinator.Guards.SetToolMetadata(testtool.RegistryInvoker{Registry: toolReg})
	loopRef = sessMgr.Coordinator.Runtime.CoordinatorLoop()
	loopRef.Subscriptions.SetWaitStore(&awaitstore.Store{DB: database})
	t.Cleanup(func() { loopRef.ForgetSession(context.Background(), sessID) })
	getParked := func() tools.ParkedProgram {
		parkedMu.Lock()
		defer parkedMu.Unlock()
		return parkedHandle
	}
	return sessMgr, loopRef, getParked
}

func assertCoordParkedPersistedAndLedger(
	t *testing.T,
	database *db.Store,
	st *sessionstore.Repositories,
	sessID string,
	parkTurnCoverage, turn3Read int,
) {
	t.Helper()
	persistedMsgs, err := st.Transcript.GetMessages(t.Context(), sessID)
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
	if persistedAssistantCount != 3 || !foundPersistedSettlement {
		t.Fatalf("expected 3 persisted assistant messages with settlement payload, got count=%d found=%v", persistedAssistantCount, foundPersistedSettlement)
	}
	var refreshChargeCount, fgChargeCount int
	testutil.FailErr(t, "count refresh charges", database.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM llm_calls WHERE session_id = ? AND caller = ? AND completion_tokens = 0`,
		sessID, cost.CallerCacheRefresh,
	).Scan(&refreshChargeCount))
	testutil.FailErr(t, "count foreground charges", database.QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM llm_calls WHERE session_id = ? AND caller != ?`,
		sessID, cost.CallerCacheRefresh,
	).Scan(&fgChargeCount))
	if refreshChargeCount != 1 || fgChargeCount < 3 {
		t.Fatalf("unexpected ledger attribution: refreshCharges=%d (want 1) fgCharges=%d (want >=3)", refreshChargeCount, fgChargeCount)
	}
	if parkTurnCoverage <= 0 || turn3Read < parkTurnCoverage {
		t.Fatalf("expected warm resumed history read >= parked turn cached coverage (%d) past original 5m TTL, got turn3Read=%d", parkTurnCoverage, turn3Read)
	}
}

func TestAppCoordinatorParkedToolRefreshAndAssembledResume(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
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
	counter := promptcachesim.NewFixtureCounter("coordinator-resume", func(s string) int { return max(1, len(s)) })

	srv, simState := newCoordinatorParkedSimServer(sim, prof, counter)
	defer srv.Close()

	svc, err := llm.NewService(t.Context(), nil, nil, nil, llm.UtilityCallsDefault)
	testutil.FailErr(t, "new llm service", err)
	t.Cleanup(func() { closeServiceBounded(t, svc) })
	testutil.FailErr(t, "put provider entry", svc.PutProvider(t.Context(), llm.ProviderEntry{
		ID:      "anthropic-coord",
		Kind:    "anthropic",
		BaseURL: srv.URL,
		Models:  []modelinfo.Entry{{ID: "claude-sonnet-4-6"}},
	}))
	testutil.FailErr(t, "set provider credential", svc.SetProviderCredential(t.Context(), "anthropic-coord", "fixture-key"))
	ap := anthropic.New("anthropic-coord", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
	t.Cleanup(ap.CloseIdleConnections)
	testutil.FailErr(t, "register anthropic-coord", svc.Registry.Register(ap))
	svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	thinkOff := false
	testutil.FailErr(t, "put global policy", svc.Policy.PutGlobal(llm.ModelPolicy{
		Coordinator: llm.ModelRef{ProviderID: "anthropic-coord", Model: "claude-sonnet-4-6"},
		ThinkingOverrides: []modelcall.ThinkingOverride{{
			ProviderID: "anthropic-coord", Model: "claude-sonnet-4-6", Mode: "fixed", Enabled: &thinkOff,
		}},
	}))

	tracker := cost.NewSQLTracker(database, fixedTestPricer{})
	lim := settings.DefaultSessionLimits()
	lim.SpendCeilingEnabled = true
	lim.SessionSpendCeilingUSD = 10.00
	sessMgr, loopRef, getParked := setupCoordParkedHost(t, database, st, svc, tracker, lim, sess.ID)

	tickCh := make(chan time.Time, 2)
	b := &serveBuilder{
		startup:   startupBootstrap{ctx: t.Context()},
		storage:   persistence.Runtime{Database: database, Sessions: st},
		providers: providers.Runtime{Service: svc, Costs: tracker},
		sessions:  &sessions.Runtime{Manager: sessMgr},
		server:    server.Runtime{Coordinator: sessMgr.Coordinator.Runtime},
	}
	b.wireCacheRefreshWithClock(clk, tickCh)

	priorPrompt := "Review the repository layout before running tests. " + strings.Repeat("initial context ", 150)
	_, err = sessMgr.Submissions.Prompt(t.Context(), sess.ID, priorPrompt)
	testutil.FailErr(t, "coordinator turn 1 (history baseline) submission", err)

	userPrompt := "Please run the full build suite. " + strings.Repeat("context detail ", 180)
	_, err = sessMgr.Submissions.Prompt(t.Context(), sess.ID, userPrompt)
	testutil.FailErr(t, "coordinator turn 2 (parked tool) submission", err)

	parked := getParked()
	if parked == nil {
		msgs, _ := st.Transcript.GetMessages(t.Context(), sess.ID)
		t.Fatalf("expected command tool to park via ProgramParking; transcript=%+v", msgs)
	}

	simState.wireMu.Lock()
	diagBeforeTick := strings.Join(simState.fgDiag, " || ")
	parkTurnIdx := len(simState.fgMarkerCounts) - 1
	var parkMarkers, parkWrite5M int
	if parkTurnIdx >= 0 {
		parkMarkers = simState.fgMarkerCounts[parkTurnIdx]
		parkWrite5M = simState.fgWrites5M[parkTurnIdx]
	}
	simState.wireMu.Unlock()
	if parkMarkers < 2 || parkWrite5M <= 0 {
		t.Fatalf("expected parked foreground turn to emit >=2 cache markers with 5m history write > 0, got markers=%d w5m=%d fgDiag=[%s]",
			parkMarkers, parkWrite5M, diagBeforeTick)
	}
	if !svc.CacheRefresh.HasActivePark(sess.ID, "coordinator") {
		t.Fatalf("expected active cache-refresh park immediately after ProgramParking; fgDiag=[%s]", diagBeforeTick)
	}

	clk.Advance(4*time.Minute + 35*time.Second)
	tickCh <- clk.Now()
	waitForBounded(t, 10*time.Second, "background cache refresh fires while parked", func() bool {
		return simState.refreshHits.Load() == 1
	}, func() string {
		simState.wireMu.Lock()
		nFg, reads, writes, diagStr := len(simState.fgBodies), append([]int(nil), simState.fgReads...), append([]int(nil), simState.fgWrites...), strings.Join(simState.fgDiag, " || ")
		simState.wireMu.Unlock()
		return fmt.Sprintf("hasPark=%v nFg=%d reads=%v writes=%v refreshHits=%d fgDiag=[%s]",
			svc.CacheRefresh.HasActivePark(sess.ID, "coordinator"), nFg, reads, writes, simState.refreshHits.Load(), diagStr)
	})
	waitForBounded(t, 10*time.Second, "SQLite llm_calls records cache_refresh receipt", func() bool {
		var cnt int
		_ = database.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM llm_calls WHERE session_id = ? AND caller = ? AND completion_tokens = 0 AND estimated_nano_usd > 0`,
			sess.ID, cost.CallerCacheRefresh,
		).Scan(&cnt)
		return cnt == 1
	})

	clk.Advance(3 * time.Minute)
	parked.Settle(t.Context(), "build passed: 42 tests green", nil)
	select {
	case <-simState.turn3Done:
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

	simState.wireMu.Lock()
	if len(simState.fgBodies) != 3 {
		simState.wireMu.Unlock()
		t.Fatalf("expected 3 foreground wire sends (history turn + parked tool turn + resumed turn), got %d", len(simState.fgBodies))
	}
	parkTurnCoverage := simState.fgReads[1] + simState.fgWrites[1]
	turn3Body := simState.fgBodies[2]
	turn3Read := simState.fgReads[2]
	simState.wireMu.Unlock()

	assertResumedTurn3WirePayload(t, turn3Body)
	assertCoordParkedPersistedAndLedger(t, database, st, sess.ID, parkTurnCoverage, turn3Read)
	assertStandingOnlyNegativeControl(t, st, svc)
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

func waitForBounded(t *testing.T, timeout time.Duration, desc string, cond func() bool, diag ...func() string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			var extra string
			for _, fn := range diag {
				if fn != nil {
					extra += "\ndiag: " + fn()
				}
			}
			buf := make([]byte, 64*1024)
			n := runtime.Stack(buf, true)
			t.Fatalf("timed out after %v waiting for %s%s\nstacks:\n%s", timeout, desc, extra, buf[:n])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func newChildAttributionSimServer(failNextRefresh *atomic.Bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var raw struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(body, &raw)
		isRefresh := raw.MaxTokens == 0
		if isRefresh && failNextRefresh.Load() {
			http.Error(w, "upstream transient failure", http.StatusInternalServerError)
			return
		}
		w.Header().Set("content-type", "application/json")
		usage := map[string]any{
			"input_tokens": 0, "output_tokens": 0,
			"cache_read_input_tokens": 0, "cache_creation_input_tokens": 10000,
			"cache_creation": map[string]any{"ephemeral_1h_input_tokens": 4000, "ephemeral_5m_input_tokens": 6000},
		}
		if isRefresh {
			usage = map[string]any{
				"input_tokens": 0, "output_tokens": 0,
				"cache_read_input_tokens": 10000, "cache_creation_input_tokens": 0,
				"cache_creation": map[string]any{"ephemeral_1h_input_tokens": 0, "ephemeral_5m_input_tokens": 0},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_child", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
			"content": []map[string]any{{"type": "text", "text": "ok"}}, "stop_reason": "end_turn",
			"usage": usage,
		})
	}))
}

func TestAppCacheRefreshChildAttributionProjectReportAndUnknown(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	database := testdbfixture.Open(t, "app-child-attribution.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := sessionstore.NewSQL(database)
	rootSess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create root session", err)
	childA, err := st.Sessions.CreateChild(t.Context(), rootSess, wire.SpawnChildRequest{AgentType: "worker"})
	testutil.FailErr(t, "create child A", err)
	childB, err := st.Sessions.CreateChild(t.Context(), rootSess, wire.SpawnChildRequest{AgentType: "worker"})
	testutil.FailErr(t, "create child B", err)
	for _, s := range []*wire.Session{childA, childB} {
		testutil.FailErr(t, "bind child model", st.Sessions.UpdateSession(t.Context(), s.ID, func(ws *wire.Session) {
			ws.ProviderID = "anthropic-child"
			ws.Model = "claude-sonnet-4-6"
		}))
		testutil.FailErr(t, "seed child message", st.Transcript.AppendMessages(t.Context(), s.ID, wire.Message{
			ID: "h1-" + s.ID, Role: wire.MessageRoleUser, Content: strings.Repeat("child history ", 200),
		}))
	}

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}

	var failNextRefresh atomic.Bool
	srv := newChildAttributionSimServer(&failNextRefresh)
	defer srv.Close()

	svc, err := llm.NewService(t.Context(), nil, nil, nil, llm.UtilityCallsDefault)
	testutil.FailErr(t, "new llm service", err)
	t.Cleanup(func() { closeServiceBounded(t, svc) })
	testutil.FailErr(t, "put catalog entry", svc.Catalog.Put(llm.ProviderEntry{
		ID: "anthropic-child", Kind: "anthropic", BaseURL: srv.URL,
	}))
	testutil.FailErr(t, "reload catalog", svc.Catalog.Reload())
	ap := anthropic.New("anthropic-child", srv.URL, "fixture-key", []modelinfo.Entry{{ID: "claude-sonnet-4-6"}}).WithPromptCache(policy)
	t.Cleanup(ap.CloseIdleConnections)
	testutil.FailErr(t, "register anthropic-child", svc.Registry.Register(ap))
	svc.Registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))

	tracker := cost.NewSQLTracker(database, fixedTestPricer{})
	lim := settings.DefaultSessionLimits()
	lim.SpendCeilingEnabled = true
	lim.SessionSpendCeilingUSD = 1.00
	sessMgr := session.NewHost(st, session.Models{Provider: svc, Limits: lim, Cost: tracker}, nil)
	b := &serveBuilder{
		startup:   startupBootstrap{ctx: t.Context()},
		storage:   persistence.Runtime{Database: database, Sessions: st},
		providers: providers.Runtime{Service: svc, Costs: tracker},
		sessions:  &sessions.Runtime{Manager: sessMgr},
		server:    server.Runtime{Coordinator: &coordinator.Runtime{}},
	}
	b.wireCacheRefreshWithClock(clk, make(chan time.Time))

	fg, err := svc.Registry.Get("anthropic-child")
	testutil.FailErr(t, "get foreground provider", err)
	thinkOff := false
	makeReq := func(sessionID string) modelcall.CompletionRequest {
		return modelcall.CompletionRequest{
			Model:            "claude-sonnet-4-6",
			ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
			Debug:            modelcall.RequestDebug{SessionID: sessionID, AgentType: "worker", Purpose: "turn"},
			Messages: []wire.Message{
				{ID: "sys", Role: wire.MessageRoleSystem, Content: strings.Repeat("standing ", 600), PromptCacheBreakpoint: wire.PromptCacheTierStanding},
				{ID: "h1-" + sessionID, Ord: 1, Role: wire.MessageRoleUser, Content: strings.Repeat("child history ", 200), PromptCacheBreakpoint: wire.PromptCacheTierHistory},
			},
		}
	}

	// 1. Child A succeeds on foreground, parks, and completes a priced refresh.
	_, err = fg.Complete(t.Context(), makeReq(childA.ID))
	testutil.FailErr(t, "child A foreground", err)
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: childA.ID, AgentID: "worker", LeaseID: "L-child-a",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected child A park transfer")
	}
	clk.Advance(4*time.Minute + 35*time.Second)
	outA := svc.CacheRefresh.Step(t.Context(), childA.ID, "worker")
	if !outA.Succeeded || outA.CostNanoUSD <= 0 {
		t.Fatalf("expected child A refresh to succeed with positive cost, got %+v", outA)
	}

	// Verify child A's refresh rolled up into BOTH root session Summary and ProjectReport
	// with preserved ProjectID/ParentSessionID, RateSnapshot, and 0 invented summarizer/worker counts.
	rootSum, err := tracker.Summary(t.Context(), wire.CostScopeSession, rootSess.ID, "")
	testutil.FailErr(t, "root session summary", err)
	if rootSum.EstimatedNanoUsd != outA.CostNanoUSD ||
		rootSum.CacheRefresh == nil || rootSum.CacheRefresh.EstimatedNanoUsd != outA.CostNanoUSD ||
		rootSum.CacheRefresh.TokenTotals.CacheRead != 10000 ||
		rootSum.Summarizer.EstimatedNanoUsd != 0 || rootSum.Workers.TaskCount != 0 ||
		rootSum.EstimateCoverage != wire.CostEstimateComplete ||
		(rootSum.CacheRefresh.CacheSavings != nil && rootSum.CacheRefresh.CacheSavings.UnpricedTokens != 0) {
		t.Fatalf("root summary did not attribute priced child refresh cleanly: %+v", rootSum)
	}
	report, err := tracker.ProjectReport(t.Context(), testdbseed.DefaultProjectID, cost.ReportQuery{})
	testutil.FailErr(t, "project report", err)
	if report.Summary.EstimatedNanoUsd != outA.CostNanoUSD ||
		report.Summary.CacheRefresh == nil || report.Summary.CacheRefresh.EstimatedNanoUsd != outA.CostNanoUSD ||
		len(report.Sessions) != 1 || report.Sessions[0].Cost.EstimatedNanoUsd != outA.CostNanoUSD {
		t.Fatalf("project report did not roll up child refresh: %+v", report)
	}

	// 2. Child B hits an unknown settlement (HTTP 500 -> MarkCallUnknown); verify ProjectID
	// and ParentSessionID were preserved on BeginCall so root Summary and ProjectReport reflect it.
	failNextRefresh.Store(true)
	_, err = fg.Complete(t.Context(), makeReq(childB.ID))
	testutil.FailErr(t, "child B foreground", err)
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: childB.ID, AgentID: "worker", LeaseID: "L-child-b",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected child B park transfer")
	}
	clk.Advance(4*time.Minute + 35*time.Second)
	outB := svc.CacheRefresh.Step(t.Context(), childB.ID, "worker")
	if !outB.Attempted || outB.Succeeded || outB.Reason != "dispatch_error" {
		t.Fatalf("expected child B refresh to settle as unknown dispatch_error, got %+v", outB)
	}
	var unkProj, unkParent, unkStatus string
	testutil.FailErr(t, "read unknown llm_calls row", database.QueryRowContext(t.Context(),
		`SELECT project_id, parent_session_id, status FROM llm_calls WHERE id = ?`, outB.CallID,
	).Scan(&unkProj, &unkParent, &unkStatus))
	if unkProj != testdbseed.DefaultProjectID || unkParent != rootSess.ID || unkStatus != "unknown" {
		t.Fatalf("unknown refresh row missing attribution: proj=%q parent=%q status=%q", unkProj, unkParent, unkStatus)
	}
	rootSum2, err := tracker.Summary(t.Context(), wire.CostScopeSession, rootSess.ID, "")
	testutil.FailErr(t, "root session summary after unknown", err)
	if rootSum2.UnknownCalls != 1 || rootSum2.UnknownChargedCalls != 1 ||
		rootSum2.EstimateCoverage != wire.CostEstimateLowerBound || rootSum2.EstimatedNanoUsd != outA.CostNanoUSD {
		t.Fatalf("root summary after unknown child refresh = %+v", rootSum2)
	}
	report2, err := tracker.ProjectReport(t.Context(), testdbseed.DefaultProjectID, cost.ReportQuery{})
	testutil.FailErr(t, "project report after unknown", err)
	if report2.Summary.UnknownCalls != 1 || report2.Summary.UnknownChargedCalls != 1 ||
		report2.Summary.EstimateCoverage != wire.CostEstimateLowerBound {
		t.Fatalf("project report after unknown child refresh = %+v", report2.Summary)
	}
}

type switchableTestPricer struct {
	mu      sync.Mutex
	read1K  float64
	out1K   float64
	w5m1K   float64
	w1h1K   float64
	tiers   []pricing.PromptTier
	source  string
	asOf    time.Time
	failErr error
}

func (p *switchableTestPricer) EstimateCost(_, _ string, usage cost.TokenUsage) (cost.CostEstimate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.failErr != nil {
		return cost.CostEstimate{}, p.failErr
	}
	in := 0.003
	out := p.out1K
	read := p.read1K
	w5m := p.w5m1K
	if w5m == 0 {
		w5m = 0.00375
	}
	w1h := p.w1h1K
	if w1h == 0 {
		w1h = 0.006
	}
	rate := pricing.Rate{
		InputPer1K:        &in,
		OutputPer1K:       &out,
		CacheReadPer1K:    &read,
		CacheWritePer1K:   &w5m,
		CacheWrite1HPer1K: &w1h,
		Tiers:             p.tiers,
	}
	est := cost.ApplyRate(rate, usage)
	est.PricingSource = p.source
	est.PricedAsOf = p.asOf
	return est, nil
}

func (p *switchableTestPricer) NoCharge(string, string) bool { return false }

func newPricingBasisSimServer(pricer *switchableTestPricer, mode, refreshCount *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var raw struct {
			MaxTokens int `json:"max_tokens"`
		}
		_ = json.Unmarshal(body, &raw)
		isRefresh := raw.MaxTokens == 0
		usage := map[string]any{
			"input_tokens": 0, "output_tokens": 0,
			"cache_read_input_tokens": 0, "cache_creation_input_tokens": 10000,
			"cache_creation": map[string]any{"ephemeral_1h_input_tokens": 4000, "ephemeral_5m_input_tokens": 6000},
		}
		if isRefresh {
			refreshCount.Add(1)
			switch mode.Load() {
			case 1:
				pricer.mu.Lock()
				pricer.read1K = 0.003
				pricer.source = "changed-tariff"
				pricer.mu.Unlock()
			case 2:
				pricer.mu.Lock()
				pricer.failErr = errors.New("pricing feed unavailable")
				pricer.mu.Unlock()
			case 3:
				usage = map[string]any{
					"input_tokens": 0, "output_tokens": 0,
					"cache_read_input_tokens": 0, "cache_creation_input_tokens": 10000,
					"cache_creation": map[string]any{"ephemeral_1h_input_tokens": 4000, "ephemeral_5m_input_tokens": 6000},
				}
			}
			if mode.Load() != 3 {
				usage = map[string]any{
					"input_tokens": 0, "output_tokens": 10,
					"cache_read_input_tokens": 10000, "cache_creation_input_tokens": 300,
					"cache_creation": map[string]any{"ephemeral_1h_input_tokens": 100, "ephemeral_5m_input_tokens": 200},
				}
			}
		}
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "msg_rate", "type": "message", "role": "assistant", "model": "claude-sonnet-4-6",
			"content": []map[string]any{{"type": "text", "text": "ok"}}, "stop_reason": "end_turn",
			"usage": usage,
		})
	}))
}

func TestAppCacheRefreshAdmissionPricingBasisInvariants(t *testing.T) {
	t.Setenv(configdir.EnvConfigDir, t.TempDir())
	t.Setenv("LYCAON_LLM_MOCK", "")
	t.Setenv("LYCAON_LLM_MANUAL", "")
	database := testdbfixture.Open(t, "app-pricing-basis.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	st := sessionstore.NewSQL(database)
	sess, err := st.Sessions.Create(t.Context(), wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	testutil.FailErr(t, "bind model", st.Sessions.UpdateSession(t.Context(), sess.ID, func(s *wire.Session) {
		s.ProviderID = "anthropic-rate"
		s.Model = "claude-sonnet-4-6"
	}))
	testutil.FailErr(t, "seed message", st.Transcript.AppendMessages(t.Context(), sess.ID, wire.Message{
		ID: "h1", Role: wire.MessageRoleUser, Content: strings.Repeat("history ", 200),
	}))

	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := promptcachesim.NewFakeClock(t0)
	pricer := &switchableTestPricer{
		read1K: 0.0003, // $0.30/M -> 300 nano/tok
		out1K:  0.015,  // $15/M -> 15000 nano/tok
		source: "admitted-feed",
		asOf:   t0,
	}

	var mode atomic.Int32 // 1=mutate tariff in-flight, 2=fail pricer in-flight
	var refreshCount atomic.Int32
	srv := newPricingBasisSimServer(pricer, &mode, &refreshCount)
	defer srv.Close()

	policy := providerprofile.PromptCachePolicy{
		Mode: providerprofile.PromptCacheExplicitBreakpoints,
		Lifetime: providerprofile.PromptCacheLifetime{
			Standing: providerprofile.CacheDuration(time.Hour),
			History:  providerprofile.CacheDuration(5 * time.Minute),
		},
	}
	lim := settings.DefaultSessionLimits()
	lim.SpendCeilingEnabled = true
	lim.SessionSpendCeilingUSD = 0.10 // $0.10 ceiling (100M nano)
	svc, _, _ := setupAppCacheRefreshStack(t, database, st, clk, make(chan time.Time), "anthropic-rate", srv.URL, policy, pricer, lim)

	fg, err := svc.Registry.Get("anthropic-rate")
	testutil.FailErr(t, "get foreground provider", err)
	thinkOff := false
	req := modelcall.CompletionRequest{
		Model:            "claude-sonnet-4-6",
		ThinkingOverride: &modelcall.ThinkingOverride{Enabled: &thinkOff},
		Debug:            modelcall.RequestDebug{SessionID: sess.ID, AgentType: "coordinator", Purpose: "turn"},
		Messages: []wire.Message{
			{ID: "sys", Role: wire.MessageRoleSystem, Content: strings.Repeat("standing ", 600), PromptCacheBreakpoint: wire.PromptCacheTierStanding},
			{ID: "h1", Ord: 1, Role: wire.MessageRoleUser, Content: strings.Repeat("history ", 200), PromptCacheBreakpoint: wire.PromptCacheTierHistory},
		},
	}

	assertPricingBasisMidDispatchSubcases(t, database, clk, fg, svc, sess.ID, req, pricer, &mode, &refreshCount)
	assertPricingBasisPreDispatchAndMissSubcases(t, database, clk, fg, svc, sess.ID, req, pricer, &mode, &refreshCount)
}

func assertPricingBasisMidDispatchSubcases(
	t *testing.T,
	database *db.Store,
	clk *promptcachesim.FakeClock,
	fg modelcall.Provider,
	svc *llm.Service,
	sessID string,
	req modelcall.CompletionRequest,
	pricer *switchableTestPricer,
	mode, refreshCount *atomic.Int32,
) {
	t.Helper()
	// Subcase 1: Tariff changes mid-dispatch -> settles at admission basis.
	mode.Store(1)
	_, err := fg.Complete(t.Context(), req)
	testutil.FailErr(t, "fg 1", err)
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sessID, AgentID: "coordinator", LeaseID: "L-rate-1",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer 1")
	}
	clk.Advance(4*time.Minute + 35*time.Second)
	out1 := svc.CacheRefresh.Step(t.Context(), sessID, "coordinator")
	if !out1.Succeeded || out1.CostNanoUSD != 4_500_000 {
		t.Fatalf("expected admission-basis settlement 4_500_000, got %+v", out1)
	}
	var gotSource, gotSnap string
	var gotComp, gotRead, gotWrite, gotWrite1H int
	var gotNano int64
	testutil.FailErr(t, "read settled row 1", database.QueryRowContext(t.Context(),
		`SELECT pricing_source, rate_snapshot, completion_tokens, cache_read_tokens, cache_write_tokens, cache_write_1h_tokens, estimated_nano_usd FROM llm_calls WHERE id = ?`,
		out1.CallID,
	).Scan(&gotSource, &gotSnap, &gotComp, &gotRead, &gotWrite, &gotWrite1H, &gotNano))
	if gotSource != "admitted-feed" || !strings.Contains(gotSnap, "0.0003") ||
		gotComp != 10 || gotRead != 10000 || gotWrite != 300 || gotWrite1H != 100 || gotNano != 4_500_000 {
		t.Fatalf("row 1 did not preserve admission basis + durable usage: src=%q snap=%s comp=%d read=%d write=%d w1h=%d nano=%d",
			gotSource, gotSnap, gotComp, gotRead, gotWrite, gotWrite1H, gotNano)
	}

	// Subcase 2: Pricer fails mid-dispatch -> settles with admission snapshot intact,
	// then next refresh attempt fails closed at admission (pricing_unavailable, 0 sends).
	pricer.mu.Lock()
	pricer.read1K = 0.0003
	pricer.source = "admitted-feed-2"
	pricer.failErr = nil
	pricer.mu.Unlock()
	mode.Store(2)
	_, err = fg.Complete(t.Context(), req)
	testutil.FailErr(t, "fg 2", err)
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sessID, AgentID: "coordinator", LeaseID: "L-rate-2",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer 2")
	}
	clk.Advance(4*time.Minute + 35*time.Second)
	out2 := svc.CacheRefresh.Step(t.Context(), sessID, "coordinator")
	if !out2.Succeeded || out2.CostNanoUSD != 4_500_000 {
		t.Fatalf("mid-dispatch pricer error must not drop admission basis, got %+v", out2)
	}
	sendsBefore := refreshCount.Load()
	clk.Advance(4*time.Minute + 35*time.Second)
	out3 := svc.CacheRefresh.Step(t.Context(), sessID, "coordinator")
	if !out3.Suppressed || !out3.EndedForPark || out3.Reason != "pricing_unavailable" || refreshCount.Load() != sendsBefore {
		t.Fatalf("unavailable pricing at admission must fail closed with 0 sends, got out=%+v sends=%d/%d", out3, refreshCount.Load(), sendsBefore)
	}
}

func assertPricingBasisPreDispatchAndMissSubcases(
	t *testing.T,
	database *db.Store,
	clk *promptcachesim.FakeClock,
	fg modelcall.Provider,
	svc *llm.Service,
	sessID string,
	req modelcall.CompletionRequest,
	pricer *switchableTestPricer,
	mode, refreshCount *atomic.Int32,
) {
	t.Helper()
	// Subcase 3: Pre-dispatch tariff rise across the spend ceiling blocks send.
	pricer.mu.Lock()
	pricer.read1K = 0.0003
	pricer.w5m1K = 0.00375
	pricer.w1h1K = 0.006
	pricer.source = "admitted-feed-3"
	pricer.failErr = nil
	pricer.mu.Unlock()
	mode.Store(0)
	_, err := fg.Complete(t.Context(), req)
	testutil.FailErr(t, "fg 3", err)
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sessID, AgentID: "coordinator", LeaseID: "L-rate-3",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer 3")
	}
	pricer.mu.Lock()
	pricer.w5m1K = 0.020
	pricer.w1h1K = 0.030
	pricer.mu.Unlock()
	sendsBeforeRise := refreshCount.Load()
	clk.Advance(4*time.Minute + 35*time.Second)
	out4 := svc.CacheRefresh.Step(t.Context(), sessID, "coordinator")
	if !out4.Suppressed || !out4.EndedForPark || out4.Reason != "insufficient_spend_headroom" || refreshCount.Load() != sendsBeforeRise {
		t.Fatalf("pre-dispatch tariff rise across ceiling must fail closed with 0 sends, got out=%+v sends=%d/%d",
			out4, refreshCount.Load(), sendsBeforeRise)
	}

	// Subcase 4: Tier boundary selection — upper tier over ceiling blocks send.
	hiIn, hiOut, hiRead, hi5m, hi1h := 0.012, 0.030, 0.0012, 0.015, 0.024
	pricer.mu.Lock()
	pricer.read1K = 0.0003
	pricer.w5m1K = 0.00375
	pricer.w1h1K = 0.006
	pricer.tiers = []pricing.PromptTier{{
		AboveTokens: 8000,
		Rate: pricing.Rate{
			InputPer1K: &hiIn, OutputPer1K: &hiOut, CacheReadPer1K: &hiRead,
			CacheWritePer1K: &hi5m, CacheWrite1HPer1K: &hi1h,
		},
	}}
	pricer.source = "tiered-feed"
	pricer.failErr = nil
	pricer.mu.Unlock()
	mode.Store(0)
	_, err = fg.Complete(t.Context(), req)
	testutil.FailErr(t, "fg 4", err)
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sessID, AgentID: "coordinator", LeaseID: "L-rate-tier",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer 4")
	}
	sendsBeforeTier := refreshCount.Load()
	clk.Advance(4*time.Minute + 35*time.Second)
	outTier := svc.CacheRefresh.Step(t.Context(), sessID, "coordinator")
	if !outTier.Suppressed || !outTier.EndedForPark || outTier.Reason != "insufficient_spend_headroom" || refreshCount.Load() != sendsBeforeTier {
		t.Fatalf("upper tier over ceiling must block refresh with 0 sends, got out=%+v sends=%d/%d",
			outTier, refreshCount.Load(), sendsBeforeTier)
	}

	// Subcase 5: Persisted miss row preserves negative cache_savings_nano_usd.
	pricer.mu.Lock()
	pricer.tiers = nil
	pricer.source = "miss-feed"
	pricer.mu.Unlock()
	mode.Store(3)
	_, err = fg.Complete(t.Context(), req)
	testutil.FailErr(t, "fg 5", err)
	if !svc.CacheRefresh.TransferToPark(cacherefresh.Lease{
		SessionID: sessID, AgentID: "coordinator", LeaseID: "L-rate-miss",
		Triggers: []cacherefresh.WaitTriggerKind{cacherefresh.TriggerLocalProcess},
	}) {
		t.Fatal("expected park transfer 5")
	}
	clk.Advance(4*time.Minute + 35*time.Second)
	outMiss := svc.CacheRefresh.Step(t.Context(), sessID, "coordinator")
	if !outMiss.Attempted || outMiss.Succeeded || !outMiss.EndedForPark || outMiss.Reason != "provider_cache_miss" {
		t.Fatalf("expected provider_cache_miss ending park, got %+v", outMiss)
	}
	var missSavings, missNano int64
	testutil.FailErr(t, "read persisted miss row", database.QueryRowContext(t.Context(),
		`SELECT cache_savings_nano_usd, estimated_nano_usd FROM llm_calls WHERE id = ?`,
		outMiss.CallID,
	).Scan(&missSavings, &missNano))
	if missSavings >= 0 || missNano <= 0 {
		t.Fatalf("persisted miss row must preserve negative cache_savings_nano_usd and positive cost, got savings=%d nano=%d",
			missSavings, missNano)
	}
}
