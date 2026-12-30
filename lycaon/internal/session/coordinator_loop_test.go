//go:build integration

package session_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprint/blueprinttest"
	"github.com/lycaon/lycaon/internal/conditions"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	loopwake "github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/reenter"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/conditionstest"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workflow"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowpersistence "github.com/lycaon/lycaon/internal/workflow/persistence"
	workflowphases "github.com/lycaon/lycaon/internal/workflow/phases"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func wireImplementConvergenceHooks(t *testing.T, mgr *session.Host, wfMgr *workflow.RunManager, q session.WorkerCycleTasks) {
	t.Helper()
	reg, err := conditions.NewDefaultRegistry(conditions.RegistryDeps{
		WorkerCycleIdle: func(projectID, sessionID, completingJobID string) (bool, error) {
			return workeroutcomes.ParentSessionWorkerCycleIdle(context.Background(), q, projectID, sessionID, completingJobID)
		},
	})
	testutil.FailErr(t, "NewDefaultRegistry", err)
	wfMgr.SetConditionRegistry(reg)
	wfMgr.Phases.PhaseReenterHook = func(ctx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) {
		if rc == nil {
			return
		}
		kickID := strings.TrimSpace(def.OnReenter.InjectKick)
		if kickID == "" {
			return
		}
		if id, ok := anchor.ParseID(kickID); ok {
			env, err := mgr.Workers.Results.EnvelopeForTerminal(ctx, rc.SessionID, "")
			testutil.FailErr(t, "read the worker's envelope", err)
			mgr.Coordinator.Guidance.Emit(ctx, rc.SessionID, id, env)
		}
	}
	wfMgr.Children.EnsurePhaseWork = func(ctx context.Context, run *wire.WorkflowRun, req workflow.PhaseWorkRequest) (workflow.WakeOutcome, error) {
		if !req.NudgeCoordinator || run == nil {
			return workflow.WakeOutcomeHeld, nil
		}
		vars, _ := wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
		wake := runstate.PhaseWakeFromVars(vars, run)
		previousPhase, newPhase := wake.PreviousPhase, run.CurrentPhase
		manifest, err := wfMgr.Resolver.ForRunID(ctx, run.ID)
		if err == nil {
			if _, ok := workflowphases.ReenterLegForAdvance(manifest, previousPhase, newPhase, run.SessionID); ok {
				reenter.NudgeOnManifestReenter(ctx, mgr.Coordinator.Runtime.CoordinatorLoop().Nudges, run.SessionID, manifest, previousPhase, newPhase)
				return workflow.WakeOutcomeWoken, nil
			}
		}
		if strings.TrimSpace(previousPhase) == "" && strings.TrimSpace(newPhase) != "" {
			mgr.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(ctx, run.SessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
			return workflow.WakeOutcomeWoken, nil
		}
		if strings.TrimSpace(previousPhase) != strings.TrimSpace(newPhase) {
			return workflow.WakeOutcomeHeld, nil
		}
		mgr.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(ctx, run.SessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
		return workflow.WakeOutcomeWoken, nil
	}
	wfMgr.Phases.PhaseEnterHook = func(ctx context.Context, rc *workflowphases.RunContext, def workflowdef.PhaseDef) error {
		if rc == nil {
			return nil
		}
		mgr.Coordinator.Guidance.EmitMatch(ctx, rc.SessionID, anchor.PhaseEntered, anchor.Envelope{}, anchor.MatchContext{
			Surface:  "phase",
			Phase:    rc.Phase,
			Workflow: rc.WorkflowID,
		})
		return nil
	}
}

// drainCoordinatorAsyncTurnsOnCleanup prevents writes during temp-dir cleanup.
func drainCoordinatorAsyncTurnsOnCleanup(t *testing.T, mgr *session.Host) {
	t.Helper()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		mgr.Coordinator.WaitForTurns(ctx)
	})
}

func setImplementRunPhase(t *testing.T, wfStore *runstate.Repository, run *wire.WorkflowRun, projectDir, phase string) {
	t.Helper()
	ctx := context.Background()
	vars, err := wfStore.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	run.CurrentPhase = phase
	testutil.FailErr(t, "CommitState", wfStore.State.CommitState(ctx, run, projectDir, vars))
}

// askInRun records what the person asked for. A finished worker starts no turn
// in a chat that holds no request.
func askInRun(t *testing.T, st *store.Repositories, sess *wire.Session, run *wire.WorkflowRun) {
	t.Helper()
	testutil.FailErr(t, "record the person's request", st.Transcript.AppendMessages(t.Context(), sess.ID, wire.Message{
		Role: wire.MessageRoleUser, Origin: wire.MessageOriginUser, WorkflowRunID: run.ID, Content: "Build the game",
	}))
}

type loopFixture struct {
	rec   *llmtest.RecordingClient
	mgr   *session.Host
	wfMgr *workflow.RunManager
	store *store.Repositories
	sess  *wire.Session
}

func setupLoopFixture(t *testing.T, cfg settings.SessionLimits) loopFixture {
	t.Helper()
	testutil.SkipIfShort(t, "coordinator async loop integration")
	sqlDB := testdbfixture.Open(t, "loop wake.db")

	store := store.NewSQL(sqlDB)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ack"}}}))
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: cfg, Cost: nil}, toolstest.NewRegistry())
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	mgr.Profiles.SetAgentRegistry(agents)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))
	wirePromptTestManager(t, mgr)

	manifestRegistry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "workflow.RegistryFromDirs failed", err)
	wfStore := workflowpersistence.New(sqlDB)
	wfMgr := workflow.NewManager(wfStore, store, manifestRegistry, nil)
	wfMgr.Blueprints.Scaffold.Store = workflowpersistence.NewSessionScaffoldSQLStore(sqlDB)
	dir := t.TempDir()
	blueprintStore := blueprinttest.NewFileStore(dir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	wfMgr.Blueprints.Creator = blueprint.WorkflowBlueprintCreator{Manager: blueprintMgr}
	wfMgr.Blueprints.Getter = blueprintMgr
	wfMgr.Presentation.BlueprintGetter = blueprintMgr
	wfMgr.Approvals.Getter = blueprintMgr
	mgr.SetWorkflowDomains(&session.WorkflowDomains{Runs: wfMgr.Store.Runs, Policy: wfMgr.Policy, Ambient: wfMgr.Ambient, Blueprints: wfMgr.Blueprints, Batch: wfMgr.Batch, Slash: wfMgr.Slash, Requests: wfMgr.Requests, Feedback: wfMgr.Feedback, Transcript: wfMgr.Transcript, Asks: wfMgr.Asks, Fanout: wfMgr.Fanout, Phases: wfMgr.Phases, Reports: wfMgr.Reports, Recovery: wfMgr.Recovery, Cleanup: wfMgr})
	mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: wfMgr.Store.Runs, Approvals: wfMgr.Policy, Obligations: wfMgr.Obligations})

	ctx := context.Background()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	plan, ok := manifestRegistry.FindTriggerMatch("/plan")
	if !ok {
		t.Fatal("missing current /plan workflow")
	}
	if _, err := wfMgr.Starts.StartHuman(ctx, sess.ID, wire.StartWorkflowRunRequest{
		WorkflowID: plan.Manifest.ID, WorkflowVersion: plan.Manifest.Version, Request: "Exercise the coordinator loop",
	}); err != nil {
		testutil.FailErr(t, "wfMgr.Starts.StartHuman failed", err)
	}
	run, err := wfMgr.Store.Runs.ActiveBySession(ctx, sess.ID)
	if err != nil || run == nil {
		t.Fatal("missing active run")
	}
	run.CurrentPhase = "research"
	run.Status = wire.WorkflowRunStatusRunning
	if err := wfMgr.Store.State.Update(ctx, run); err != nil {
		testutil.FailErr(t, "wfMgr.Store.Update failed", err)
	}
	drainCoordinatorAsyncTurnsOnCleanup(t, mgr)
	return loopFixture{mgr: mgr, rec: rec, wfMgr: wfMgr, store: store, sess: sess}
}

// awaitPlanApproval puts the fixture's run on its approval phase with a plan
// that can be approved.
func awaitPlanApproval(t *testing.T, fix loopFixture) {
	t.Helper()
	ctx := t.Context()
	registry, err := conditions.NewDefaultRegistry(conditionstest.Dependencies())
	testutil.FailErr(t, "condition registry", err)
	fix.wfMgr.SetConditionRegistry(registry)
	run, err := fix.wfMgr.Store.Runs.ActiveBySession(ctx, fix.sess.ID)
	if err != nil || run == nil {
		t.Fatalf("active run: %+v, %v", run, err)
	}
	path := filepath.Join(fix.sess.WorkspacePath, run.BlueprintPath)
	testutil.FailErr(t, "create the blueprint folder", os.MkdirAll(filepath.Dir(path), 0o755))
	testutil.FailErr(t, "write a valid plan", os.WriteFile(path, []byte(conditionstest.PlanStub), 0o600))
	run.CurrentPhase = "approve"
	testutil.FailErr(t, "enter the approval phase", fix.wfMgr.Store.State.Update(ctx, run))
	vars, err := fix.wfMgr.Store.Runs.GetScaffoldVars(ctx, run.ID)
	testutil.FailErr(t, "GetScaffoldVars", err)
	vars = runstate.StampHumanApprovalPhase(vars, &workflowdef.HumanApprovalConfig{}, run.BlueprintPath)
	testutil.FailErr(t, "UpdateVars", fix.wfMgr.Store.State.UpdateVars(ctx, run, t.TempDir(), vars))
}

func TestShouldLoopWakeDeniesHumanApprovalAwaiting(t *testing.T) {
	fix := setupLoopFixture(t, settings.DefaultSessionLimits())
	ctx := context.Background()
	awaitPlanApproval(t, fix)
	allow, reason, err := fix.mgr.Coordinator.Runtime.CoordinatorLoop().Admission.ShouldLoopWake(ctx, fix.sess.ID, anchor.LegFinished)
	testutil.FailErr(t, "fix.mgr.ShouldLoopWake failed", err)
	if allow {
		t.Fatal("expected deny while human approval is awaiting")
	}
	if reason != "human_approval_awaiting" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestShouldLoopWakeIgnoresApprovePhaseName(t *testing.T) {
	fix := setupLoopFixture(t, settings.DefaultSessionLimits())
	ctx := context.Background()
	run, err := fix.wfMgr.Store.Runs.ActiveBySession(ctx, fix.sess.ID)
	if err != nil || run == nil {
		t.Fatal("missing run")
	}
	run.CurrentPhase = "approve"
	if err := fix.wfMgr.Store.State.Update(ctx, run); err != nil {
		testutil.FailErr(t, "fix.wfMgr.Store.Update failed", err)
	}
	allow, reason, err := fix.mgr.Coordinator.Runtime.CoordinatorLoop().Admission.ShouldLoopWake(ctx, fix.sess.ID, anchor.LegFinished)
	testutil.FailErr(t, "fix.mgr.ShouldLoopWake failed", err)
	if reason == "approve_phase" || reason == "human_approval_awaiting" {
		t.Fatalf("phase name must not deny, reason=%q", reason)
	}
	if !allow {
		t.Fatalf("allow=%v reason=%q want allow without awaiting vars", allow, reason)
	}
}

func TestShouldLoopWakeDeniesWhenBusy(t *testing.T) {
	fix := setupLoopFixture(t, settings.DefaultSessionLimits())
	ctx := context.Background()
	if err := fix.store.Sessions.SetSessionStatus(ctx, fix.sess.ID, wire.SessionStatusBusy); err != nil {
		testutil.FailErr(t, "fix.store.SetSessionStatus failed", err)
	}
	finishExecution := fix.mgr.Runner.Coordinator.CoordinatorLoop().Admission.BeginPromptExecution(t.Context(), fix.sess.ID)
	defer finishExecution()
	allow, reason, err := fix.mgr.Coordinator.Runtime.CoordinatorLoop().Admission.ShouldLoopWake(ctx, fix.sess.ID, anchor.LegFinished)
	testutil.FailErr(t, "fix.mgr.ShouldLoopWake failed", err)
	if allow {
		t.Fatal("expected deny while busy")
	}
	if reason != "session_busy" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestShouldLoopWakeRespectsBudget(t *testing.T) {
	cfg := settings.DefaultSessionLimits()
	cfg.MaxCoordinatorLoopCycles = 1
	fix := setupLoopFixture(t, cfg)
	ctx := context.Background()
	run, _ := fix.wfMgr.Store.Runs.ActiveBySession(ctx, fix.sess.ID)
	if run == nil {
		t.Fatal("missing run")
	}
	if fix.mgr.Runner.Coordinator.CoordinatorLoop().Admission.ConsumeBudget(ctx, fix.sess.ID, run.ID) != "" {
		t.Fatal("expected first consume")
	}
	if fix.mgr.Runner.Coordinator.CoordinatorLoop().Admission.ConsumeBudget(ctx, fix.sess.ID, run.ID) == "" {
		t.Fatal("budget should be exhausted")
	}
}

func TestShouldLoopWakeDeniesPendingDecision(t *testing.T) {
	fix := setupLoopFixture(t, settings.DefaultSessionLimits())
	ctx := context.Background()
	run, _ := fix.wfMgr.Store.Runs.ActiveBySession(ctx, fix.sess.ID)
	if run == nil {
		t.Fatal("missing run")
	}
	vars := map[string]any{
		"user_decision": map[string]any{
			"implement": map[string]any{"pending": true, "prompt": "choose", "options": []any{"yes", "no"}},
		},
	}
	if err := fix.wfMgr.Store.State.UpdateVars(ctx, run, fix.sess.WorkspacePath, vars); err != nil {
		testutil.FailErr(t, "fix.wfMgr.Store.UpdateVars failed", err)
	}
	allow, reason, err := fix.mgr.Coordinator.Runtime.CoordinatorLoop().Admission.ShouldLoopWake(ctx, fix.sess.ID, anchor.LegFinished)
	testutil.FailErr(t, "fix.mgr.ShouldLoopWake failed", err)
	if allow {
		t.Fatal("expected deny with pending decision")
	}
	if reason != "pending_user_input" {
		t.Fatalf("reason = %q", reason)
	}
}

func TestLoopDefersUntilIdle(t *testing.T) {
	fix := setupLoopFixture(t, settings.DefaultSessionLimits())
	ctx := context.Background()
	if err := fix.store.Sessions.SetSessionStatus(ctx, fix.sess.ID, wire.SessionStatusBusy); err != nil {
		testutil.FailErr(t, "fix.store.SetSessionStatus failed", err)
	}
	finishExecution := fix.mgr.Runner.Coordinator.CoordinatorLoop().Admission.BeginPromptExecution(t.Context(), fix.sess.ID)
	defer finishExecution()
	fix.mgr.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(ctx, fix.sess.ID, anchor.LegFinished, anchor.LegFinished, "leg-1", anchor.Envelope{})
	if _, ok := fix.mgr.Runner.Coordinator.CoordinatorLoop().Nudges.Pending(fix.sess.ID); !ok {
		t.Fatal("expected deferred loop wake")
	}
	if err := fix.store.Sessions.SetSessionStatus(ctx, fix.sess.ID, wire.SessionStatusIdle); err != nil {
		testutil.FailErr(t, "fix.store.SetSessionStatus failed", err)
	}
	finishExecution()
	fix.mgr.Runner.Coordinator.CoordinatorLoop().Nudges.DrainPending(ctx, fix.sess.ID)
	testutil.WaitFor(t, "the loop wake message is stored", func() bool {
		msgs, err := fix.store.Transcript.GetMessages(ctx, fix.sess.ID)
		if err != nil {
			return false
		}
		for _, msg := range msgs {
			if msg.Kind == wire.MessageKindHostLoopWake {
				return true
			}
		}
		return false
	})
}

func TestImplementWorkerSummaryLoopWakesWithCompletingJobStillRunning(t *testing.T) {
	root := configlayout.FindModuleRoot()
	sqlDB := testdbfixture.Open(t, "implement-autocontinue-running.db")

	store := store.NewSQL(sqlDB)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "traced"}}}))
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	mgr.Profiles.SetAgentRegistry(agents)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))

	wfStore := workflowpersistence.New(sqlDB)
	bundledDir := filepath.Join(root, "config", "packs", "painted-wolf", "platform", "workflows")
	manifestRegistry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	wfMgr := workflow.NewManager(wfStore, store, manifestRegistry, nil)
	services := worker.NewSQLServices(sqlDB, 4)
	q, qReads := services.Queue, services.Tasks
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	wireImplementConvergenceHooks(t, mgr, wfMgr, qReads)
	mgr.SetWorkflowDomains(&session.WorkflowDomains{Runs: wfMgr.Store.Runs, Policy: wfMgr.Policy, Ambient: wfMgr.Ambient, Blueprints: wfMgr.Blueprints, Batch: wfMgr.Batch, Slash: wfMgr.Slash, Requests: wfMgr.Requests, Feedback: wfMgr.Feedback, Transcript: wfMgr.Transcript, Asks: wfMgr.Asks, Fanout: wfMgr.Fanout, Phases: wfMgr.Phases, Reports: wfMgr.Reports, Recovery: wfMgr.Recovery, Cleanup: wfMgr})
	mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: wfMgr.Store.Runs, Approvals: wfMgr.Policy, Obligations: wfMgr.Obligations})

	ctx := context.Background()
	dir := t.TempDir()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	drainCoordinatorAsyncTurnsOnCleanup(t, mgr)
	ref, err := workflowdef.LoadRegistryConfig(extpacks.OnDisk(bundledDir))
	testutil.FailErr(t, "LoadRegistryConfig", err)
	run, err := wfMgr.Ambient.StartAmbient(ctx, sess.ID, ref.ID, ref.Version)
	testutil.FailErr(t, "StartAmbient", err)
	setImplementRunPhase(t, wfStore, run, sess.WorkspacePath, "work")
	askInRun(t, store, sess, run)
	child, err := store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: orchestration.ProfilePathExplorer})
	testutil.FailErr(t, "create child", err)

	jobID := claimLoopWorker(t, q, wire.WorkerTask{
		ParentSessionID: sess.ID,
		ChildSessionID:  child.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: orchestration.ProfilePathExplorer,
		Prompt:    "find files",
		Brief:     "fixture",
	})

	if _, err := mgr.Workers.Summaries.Append(ctx, sess.ID, workeroutcomes.SummaryInput{
		Summary:        "Found linux_cli_adventure.html",
		JobID:          jobID,
		AgentType:      orchestration.ProfilePathExplorer,
		ChildSessionID: child.ID,
		Status:         "complete",
		CompletedAt:    autoContinuePtrTime(time.Now().UTC()),
	}); err != nil {
		testutil.FailErr(t, "append worker summary", err)
	}
	simulateWorkerJobComplete(t, mgr, q, qReads, jobID)

	testutil.WaitFor(t, "the loop wake message is stored", func() bool {
		msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
		if err != nil {
			return false
		}
		for _, msg := range msgs {
			if msg.Kind == wire.MessageKindHostLoopWake {
				return true
			}
		}
		return false
	})
}

func TestImplementWorkerCompleteFiresSingleLoopWake(t *testing.T) {
	root := configlayout.FindModuleRoot()
	sqlDB := testdbfixture.Open(t, "implement-single-autocontinue.db")

	store := store.NewSQL(sqlDB)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "synthesized"}}}))
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	mgr.Profiles.SetAgentRegistry(agents)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))

	wfStore := workflowpersistence.New(sqlDB)
	bundledDir := filepath.Join(root, "config", "packs", "painted-wolf", "platform", "workflows")
	manifestRegistry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	wfMgr := workflow.NewManager(wfStore, store, manifestRegistry, nil)
	services := worker.NewSQLServices(sqlDB, 4)
	q, qReads := services.Queue, services.Tasks
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	wireImplementConvergenceHooks(t, mgr, wfMgr, qReads)
	mgr.SetWorkflowDomains(&session.WorkflowDomains{Runs: wfMgr.Store.Runs, Policy: wfMgr.Policy, Ambient: wfMgr.Ambient, Blueprints: wfMgr.Blueprints, Batch: wfMgr.Batch, Slash: wfMgr.Slash, Requests: wfMgr.Requests, Feedback: wfMgr.Feedback, Transcript: wfMgr.Transcript, Asks: wfMgr.Asks, Fanout: wfMgr.Fanout, Phases: wfMgr.Phases, Reports: wfMgr.Reports, Recovery: wfMgr.Recovery, Cleanup: wfMgr})
	mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: wfMgr.Store.Runs, Approvals: wfMgr.Policy, Obligations: wfMgr.Obligations})

	ctx := context.Background()
	dir := t.TempDir()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	drainCoordinatorAsyncTurnsOnCleanup(t, mgr)
	ref, err := workflowdef.LoadRegistryConfig(extpacks.OnDisk(bundledDir))
	testutil.FailErr(t, "LoadRegistryConfig", err)
	run, err := wfMgr.Ambient.StartAmbient(ctx, sess.ID, ref.ID, ref.Version)
	testutil.FailErr(t, "StartAmbient", err)
	setImplementRunPhase(t, wfStore, run, sess.WorkspacePath, "work")
	askInRun(t, store, sess, run)
	child, err := store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: orchestration.ProfilePathExplorer})
	testutil.FailErr(t, "create child", err)

	jobID := claimLoopWorker(t, q, wire.WorkerTask{
		ParentSessionID: sess.ID,
		ChildSessionID:  child.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: orchestration.ProfilePathExplorer,
		Prompt:    "find files",
		Brief:     "fixture",
	})

	if _, err := mgr.Workers.Summaries.Append(ctx, sess.ID, workeroutcomes.SummaryInput{
		Summary:        "Found linux_cli_adventure.html",
		JobID:          jobID,
		AgentType:      orchestration.ProfilePathExplorer,
		ChildSessionID: child.ID,
		Status:         "complete",
		CompletedAt:    autoContinuePtrTime(time.Now().UTC()),
	}); err != nil {
		testutil.FailErr(t, "append research summary", err)
	}
	simulateWorkerJobComplete(t, mgr, q, qReads, jobID)

	testutil.WaitFor(t, "one loop wake message is stored", func() bool {
		msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
		if err != nil {
			return false
		}
		autoCount := 0
		for _, msg := range msgs {
			if msg.Kind == wire.MessageKindHostLoopWake {
				autoCount++
			}
		}
		return autoCount >= 1
	})

	drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mgr.Coordinator.WaitForTurns(drainCtx)

	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "GetMessages", err)
	autoCount := 0
	for _, msg := range msgs {
		if msg.Kind == wire.MessageKindHostLoopWake {
			autoCount++
		}
	}
	if autoCount != 1 {
		t.Fatalf("host loop wake turns = %d want 1", autoCount)
	}
	settled, err := store.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "read session after worker synthesis", err)
	if settled.Status != wire.SessionStatusIdle {
		t.Fatalf("status after worker synthesis = %q want idle", settled.Status)
	}
}

func TestImplementWorkerSummaryLoopWakesCoordinator(t *testing.T) {
	root := configlayout.FindModuleRoot()
	sqlDB := testdbfixture.Open(t, "implement-autocontinue.db")

	store := store.NewSQL(sqlDB)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "traced"}}}))
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	mgr.Profiles.SetAgentRegistry(agents)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())
	mgr.SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}))

	wfStore := workflowpersistence.New(sqlDB)
	bundledDir := filepath.Join(root, "config", "packs", "painted-wolf", "platform", "workflows")
	manifestRegistry, err := workflowdef.RegistryFromDirs("")
	testutil.FailErr(t, "RegistryFromDirs", err)
	wfMgr := workflow.NewManager(wfStore, store, manifestRegistry, nil)
	services := worker.NewSQLServices(sqlDB, 4)
	q, qReads := services.Queue, services.Tasks
	mgr.SetWorkerQueue(qReads, q, q.Branches)
	wireImplementConvergenceHooks(t, mgr, wfMgr, qReads)
	mgr.SetWorkflowDomains(&session.WorkflowDomains{Runs: wfMgr.Store.Runs, Policy: wfMgr.Policy, Ambient: wfMgr.Ambient, Blueprints: wfMgr.Blueprints, Batch: wfMgr.Batch, Slash: wfMgr.Slash, Requests: wfMgr.Requests, Feedback: wfMgr.Feedback, Transcript: wfMgr.Transcript, Asks: wfMgr.Asks, Fanout: wfMgr.Fanout, Phases: wfMgr.Phases, Reports: wfMgr.Reports, Recovery: wfMgr.Recovery, Cleanup: wfMgr})
	mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: wfMgr.Store.Runs, Approvals: wfMgr.Policy, Obligations: wfMgr.Obligations})

	ctx := context.Background()
	dir := t.TempDir()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	drainCoordinatorAsyncTurnsOnCleanup(t, mgr)
	ref, err := workflowdef.LoadRegistryConfig(extpacks.OnDisk(bundledDir))
	testutil.FailErr(t, "LoadRegistryConfig", err)
	run, err := wfMgr.Ambient.StartAmbient(ctx, sess.ID, ref.ID, ref.Version)
	testutil.FailErr(t, "StartAmbient", err)
	setImplementRunPhase(t, wfStore, run, sess.WorkspacePath, "work")
	askInRun(t, store, sess, run)
	child, err := store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: orchestration.ProfileImplementer, Prompt: "build game.py"})
	testutil.FailErr(t, "store.CreateChild failed", err)
	if err := store.Transcript.AppendMessages(ctx, child.ID,
		wire.Message{
			Role: wire.MessageRoleAssistant,
			ToolCalls: []wire.ToolCall{
				{ID: "tc1", Name: "write", Args: map[string]any{"path": "game.py"}},
			},
		},
		wire.Message{Role: wire.MessageRoleTool, Content: "Wrote game.py"},
	); err != nil {
		testutil.FailErr(t, "store.AppendMessages failed", err)
	}

	jobID := claimLoopWorker(t, q, wire.WorkerTask{
		ParentSessionID: sess.ID,
		ChildSessionID:  child.ID,
		ProjectID:       testdbseed.DefaultProjectID, WorkspacePath: dir,
		AgentType: orchestration.ProfileImplementer,
		Prompt:    "build game.py",
		Brief:     "fixture",
	})

	if _, err := mgr.Workers.Summaries.Append(ctx, sess.ID, workeroutcomes.SummaryInput{
		Summary:        "Created game.py",
		JobID:          jobID,
		AgentType:      orchestration.ProfileImplementer,
		ChildSessionID: child.ID,
		Status:         "complete",
		CompletedAt:    autoContinuePtrTime(time.Now().UTC()),
	}); err != nil {
		testutil.FailErr(t, "append implementer summary", err)
	}
	simulateWorkerJobComplete(t, mgr, q, qReads, jobID)

	testutil.WaitFor(t, "the coordinator answers the loop wake", func() bool {
		msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
		if err != nil {
			return false
		}
		assistants := 0
		hasAuto := false
		for _, msg := range msgs {
			if msg.Role == wire.MessageRoleAssistant {
				assistants++
			}
			if msg.Kind == wire.MessageKindHostLoopWake {
				hasAuto = true
			}
		}
		return assistants >= 1 && hasAuto
	})
}

func autoContinuePtrTime(t time.Time) *time.Time {
	u := t.UTC()
	return &u
}

// simulateWorkerJobComplete applies the queue and session terminal hooks.
func simulateWorkerJobComplete(t *testing.T, mgr *session.Host, q worker.WorkerQueue, tasks worker.WorkerTasks, jobID string) {
	t.Helper()
	ctx := context.Background()
	result := wire.WorkerResult{Status: "complete"}
	claimed, ok := tasks.Get(jobID)
	if !ok {
		t.Fatalf("worker job %s missing", jobID)
	}
	won, err := q.Complete(ctx, claimed, result)
	testutil.FailErr(t, "Complete", err)
	if !won {
		t.Fatal("completion claim lost")
	}
	bridge := &worker.SessionOutcomeBridge{Workers: mgr.Coordinator.Workers, Results: mgr.Workers.Results, Closure: mgr.Coordinator.ProgressClosure}
	testutil.FailErr(t, "OnWorkerComplete", bridge.OnWorkerComplete(ctx, jobID, result))
	testutil.FailErr(t, "acknowledge worker outcome", q.MarkOutcomeDelivered(ctx, jobID))
	bridge.OnOutcomeDelivered(ctx, *claimed)
}

func TestImplementWorkerSummaryPartialSkipsLoopWake(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "implement-autocontinue-partial.db")

	store := store.NewSQL(sqlDB)
	rec := llmtest.NewRecordingClient(llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{Pattern: ".", Text: "ack"}}}))
	mgr := session.NewHost(store, session.Models{Client: rec, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, toolstest.NewRegistry())
	mgr.SetOARPipeline(sessionTestOARPipeline(t), oar.NewRenderer(nil, nil))
	agents := orchestration.NewMemoryAgentRegistry()
	_ = orchestration.LoadRequiredAgentRegistry(context.Background(), agents)
	mgr.Profiles.SetAgentRegistry(agents)
	testutil.FailErr(t, "install anchor registry", mgr.Coordinator.Guidance.InstallAnchorRegistry())

	wfStore := workflowpersistence.New(sqlDB)
	wfMgr := workflow.NewManager(wfStore, store, nil, nil)
	mgr.SetWorkflowDomains(&session.WorkflowDomains{Runs: wfMgr.Store.Runs, Policy: wfMgr.Policy, Ambient: wfMgr.Ambient, Blueprints: wfMgr.Blueprints, Batch: wfMgr.Batch, Slash: wfMgr.Slash, Requests: wfMgr.Requests, Feedback: wfMgr.Feedback, Transcript: wfMgr.Transcript, Asks: wfMgr.Asks, Fanout: wfMgr.Fanout, Phases: wfMgr.Phases, Reports: wfMgr.Reports, Recovery: wfMgr.Recovery, Cleanup: wfMgr})
	mgr.SetLoopWorkflowSource(&loopwake.WorkflowDomains{Runs: wfMgr.Store.Runs, Approvals: wfMgr.Policy, Obligations: wfMgr.Obligations})
	services := worker.NewSQLServices(sqlDB, 4)
	queue, queueReads := services.Queue, services.Tasks
	mgr.SetWorkerQueue(queueReads, queue, queue.Branches)

	ctx := context.Background()
	dir := t.TempDir()

	testdbseed.InsertProjectRoot(t, sqlDB, testdbseed.DefaultProjectID, dir)

	sess, err := store.Sessions.Create(ctx, wire.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session in store", err)
	child, err := store.Sessions.CreateChild(ctx, sess, wire.SpawnChildRequest{AgentType: orchestration.ProfileImplementer, Prompt: "touch game.py"})
	testutil.FailErr(t, "store.CreateChild failed", err)
	jobID := claimLoopWorker(t, queue, wire.WorkerTask{
		ParentSessionID: sess.ID,
		ChildSessionID:  child.ID,
		ProjectID:       testdbseed.DefaultProjectID,
		WorkspacePath:   dir,
		AgentType:       orchestration.ProfileImplementer,
		Prompt:          "touch game.py",
		Brief:           "fixture",
	})
	if err := store.Transcript.AppendMessages(ctx, child.ID,
		wire.Message{
			Role:     wire.MessageRoleAssistant,
			WorkerID: jobID,
			ToolCalls: []wire.ToolCall{
				{ID: "tc1", Name: "command", Args: map[string]any{"command": "echo hi > game.py"}},
			},
		},
		wire.Message{Role: wire.MessageRoleTool, WorkerID: jobID, Content: "ok"},
	); err != nil {
		testutil.FailErr(t, "store.AppendMessages failed", err)
	}

	status, err := mgr.Workers.Summaries.Append(ctx, sess.ID, workeroutcomes.SummaryInput{
		Status:         string(wire.WorkerSummaryStatusComplete),
		Summary:        "Created game.py",
		ChangeReport:   &wire.WorkerChangeReport{Changed: &wire.ChangedPathSummary{}},
		JobID:          jobID,
		AgentType:      orchestration.ProfileImplementer,
		ChildSessionID: child.ID,
		CompletedAt:    autoContinuePtrTime(time.Now().UTC()),
	})
	testutil.FailErr(t, "AppendWorkerSummary", err)
	if status != "partial" {
		t.Fatalf("status = %q want partial", status)
	}

	drainCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	mgr.Coordinator.WaitForTurns(drainCtx)

	msgs, err := store.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "store.GetMessages failed", err)
	for _, msg := range msgs {
		if msg.Kind == wire.MessageKindHostLoopWake {
			t.Fatalf("partial worker summary must not loop-wake coordinator: %q", msg.Content)
		}
	}
}

// A save that asked while a wake was pending hears of the end of the round,
// whether the wake led to a turn or was dropped.
func TestEndOfARoundIsReportedOnceNothingIsLeftOfIt(t *testing.T) {
	limits := settings.DefaultSessionLimits()
	limits.MaxCoordinatorLoopCycles = 1
	fix := setupLoopFixture(t, limits)
	var mu sync.Mutex
	var complete []bool
	fix.mgr.Admission.SetPromotion(func(ctx context.Context, _ string) {
		roundComplete := fix.mgr.Admission.RoundComplete(ctx, fix.sess.ID)
		mu.Lock()
		defer mu.Unlock()
		complete = append(complete, roundComplete)
	})
	wake := func(leg string) {
		fix.mgr.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(t.Context(), fix.sess.ID, anchor.LegFinished, anchor.LegFinished, leg, anchor.Envelope{})
		fix.mgr.Coordinator.WaitForTurns(t.Context())
	}
	for _, tc := range []struct {
		name  string
		turns bool
	}{{"a turn answers the wake", true}, {"the wake is dropped", false}} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			complete = nil
			mu.Unlock()
			before := len(fix.rec.AllRequests())
			wake(tc.name)
			if ran := len(fix.rec.AllRequests()) > before; ran != tc.turns {
				t.Fatalf("a turn ran = %v want %v", ran, tc.turns)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(complete) == 0 || !complete[len(complete)-1] {
				t.Fatalf("reports with the round complete = %v, want one at its end", complete)
			}
		})
	}
}
