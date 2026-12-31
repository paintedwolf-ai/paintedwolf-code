package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/orchestration/orchestrationtest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeradmission/admissiontest"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// faultWorkspaces wraps workspace.Manager with deterministic gate and failure hooks.
type faultWorkspaces struct {
	*workspace.Manager
	mu        sync.Mutex
	enterGate chan struct{}
	exitGate  chan struct{}
	failErr   error
	calls     atomic.Int64
	evicted   []string
}

func (w *faultWorkspaces) CreateWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, viewID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	w.calls.Add(1)
	w.mu.Lock()
	enter, exit, fail := w.enterGate, w.exitGate, w.failErr
	w.enterGate, w.exitGate = nil, nil
	w.mu.Unlock()
	if enter != nil {
		close(enter)
	}
	if exit != nil {
		<-exit
	}
	if fail != nil {
		return nil, workspace.SandboxLayout{}, fail
	}
	return w.Manager.CreateWorkerBranch(ctx, roots, activeRootID, viewID)
}

func (w *faultWorkspaces) CreateStackedWorkerBranch(ctx context.Context, roots []projectroot.RootRef, activeRootID, viewID, parentCheckpointID string) (*workspace.Binding, workspace.SandboxLayout, error) {
	w.calls.Add(1)
	w.mu.Lock()
	fail := w.failErr
	w.mu.Unlock()
	if fail != nil {
		return nil, workspace.SandboxLayout{}, fail
	}
	return w.Manager.CreateStackedWorkerBranch(ctx, roots, activeRootID, viewID, parentCheckpointID)
}

func (w *faultWorkspaces) DestroyWorkerWorkspace(ctx context.Context, binding *workspace.Binding) error {
	w.mu.Lock()
	w.evicted = append(w.evicted, binding.Root)
	w.mu.Unlock()
	return w.Manager.DestroyWorkerWorkspace(ctx, binding)
}

type mutableLaneState struct {
	workerlane.LaneState
	mu      sync.Mutex
	recover bool
}

func (s *mutableLaneState) Readiness(ctx context.Context, root string) (bool, error) {
	s.mu.Lock()
	held := s.recover
	s.mu.Unlock()
	if held {
		return true, nil
	}
	return s.LaneState.Readiness(ctx, root)
}

type raceQualificationEnv struct {
	sqlDB      *db.Store
	primary    string
	roots      []projectroot.RootRef
	queue      *SQLQueue
	records    *workerrecords.Store
	decisions  sessiondecisions.Store
	workspaces *faultWorkspaces
	laneState  *mutableLaneState
	lanes      *WorkerLanes
	ops        *workerops.Service
	merge      *MergeService
	answer     *AnswerDecisionService
	shown      *shownOnce
	cancel     *CancelService
	reg        *tools.DefaultRegistry
	coord      workerrecords.Actor
}

func newRaceQualificationEnv(t *testing.T) *raceQualificationEnv {
	t.Helper()
	primary := t.TempDir()
	testutil.FailErr(t, "seed main.go", os.WriteFile(filepath.Join(primary, "main.go"), []byte("package main\n"), 0o644))
	sqlDB := testdbfixture.Open(t, "worker-qual-races.db")
	testdbseed.InsertProjectRootWithID(t, sqlDB, testdbseed.DefaultProjectID, "root-id", primary)
	testdbseed.InsertSession(t, sqlDB, "coord", testdbseed.DefaultProjectID)
	projects := project.NewSQLRegistry(sqlDB)

	outbox := eventoutbox.New(sqlDB, nil)
	queueServices := NewSQLServices(sqlDB, 4)
	queue := queueServices.Queue
	queue.SetEventOutbox(outbox)
	queue.Branches.SetProjectStore(projects)
	dataDir := testbaseline.DataDir(t, sqlDB)
	ledger := sourceledger.New(sqlDB, filepath.Join(dataDir, "source-content"), sourceledger.Timing{})
	queue.Branches.SetBaselineStore(ledger.Baselines)

	branchesDir := filepath.Join(dataDir, "worker-branches")
	privateGit, err := workspace.OpenPrivateGit(branchesDir)
	testutil.FailErr(t, "open private git", err)
	rec := openEngineRecovery(t, dataDir, privateGit)
	mgr := workspace.NewManager(branchesDir, platform.NewSelector(platform.Config{}), workspace.Filesystem{}).WithPrivateGit(privateGit).WithRecovery(rec)
	queue.Branches.SetWorkerWorkspaceManager(mgr)
	fw := &faultWorkspaces{Manager: mgr}
	records := workerrecords.New(sqlDB)
	ls := &mutableLaneState{LaneState: workerlane.NewM14State(queue.reads)}
	lanes := &WorkerLanes{Lanes: workerlane.New(fw, records), Records: records, State: ls, Checkpoints: rec}
	queue.Branches.SetWorkerLanes(lanes)

	decisions := sessiondecisions.NewSQL(sqlDB)
	ops := &workerops.Service{Coordination: admissiontest.Allow(),
		Reader: workerops.Reader{
			Records: records, Jobs: queue.reads, Decisions: decisions,
			Readiness: func(ctx context.Context, actor workerrecords.Actor, workerID string) (workerstate.RecoveryCause, error) {
				prep, ok, err := records.LatestPreparation(ctx, actor, workerID)
				if err != nil || !ok {
					return workerstate.NoRecovery, err
				}
				recovery, err := ls.Readiness(ctx, prep.PreparationRef)
				if recovery {
					return workerstate.RecoveryNeeded, err
				}
				return workerstate.NoRecovery, err
			},
		},
		Agents:           prompts.AgentMutationCapable,
		ResumeReadyWaits: func(context.Context) (int, error) { return 0, nil },
	}

	cfg, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rejectFmt := guidance.NewStaticRejectFormatter(cfg)

	merge := &MergeService{
		Queue: queue.reads, Branches: queue.Branches,
		Store:        queueServices.Promotions,
		Projects:     projects,
		Workspace:    mgr,
		Reject:       rejectFmt,
		Names:        records,
		Sessions:     queue.reads,
		SourceLedger: ledger,
		DataDir:      dataDir,
		Lanes:        lanes,
	}

	msgStore := sessionstore.NewSQL(sqlDB)
	msgStore.SetEventOutbox(outbox, &events.Publisher{})
	shown := &shownOnce{taken: map[string]bool{}, hidden: map[string]bool{}}
	answer := &AnswerDecisionService{
		Queue: queue, Tasks: queue.reads, Decisions: decisions, Resolver: NewSQLDecisionResolver(msgStore, queue),
		Reject: rejectFmt, Shown: shown,
	}
	cancel := &CancelService{Queue: queue, Tasks: queue.reads, Reject: rejectFmt, Names: records}

	reg := tools.NewDefaultRegistry()
	agents := orchestrationtest.Registry(t)
	plan := plantest.New(t, plantest.Deps(records))
	testutil.FailErr(t, "register task", RegisterTaskTool(reg, TaskToolDeps{
		Coordination: admissiontest.Allow(),
		Queue:        queue, Agents: agents, Workers: DefaultWorkersConfig(), WorkerRecords: records, Reviews: ops, Plan: plan, ComposePrompt: testComposePrompt,
	}))
	testutil.FailErr(t, "register worker tools", RegisterWorkerTools(reg, WorkerToolDeps{Ops: ops, Queue: queue, Tasks: queue.reads, Workers: DefaultWorkersConfig(), Plan: plan, ComposePrompt: testComposePrompt}))
	testutil.FailErr(t, "register overlay tools", RegisterOverlayTools(reg, OverlayToolDeps{Merge: merge, Results: ops}))
	testutil.FailErr(t, "register answer tool", RegisterAnswerDecisionTool(reg, AnswerDecisionToolDeps{Answer: answer, Workers: ops}))
	testutil.FailErr(t, "register cancel tool", RegisterWorkerCancelTool(reg, CancelToolDeps{Cancel: cancel, Workers: ops}))

	return &raceQualificationEnv{
		sqlDB:      sqlDB,
		primary:    primary,
		roots:      []projectroot.RootRef{{ID: "root-id", Label: "primary", Path: primary, IsPrimary: true}},
		queue:      queue,
		records:    records,
		decisions:  decisions,
		workspaces: fw,
		laneState:  ls,
		lanes:      lanes,
		ops:        ops,
		merge:      merge,
		answer:     answer,
		shown:      shown,
		cancel:     cancel,
		reg:        reg,
		coord:      workerrecords.Actor{SessionID: "coord", Role: workerrecords.RoleCoordinator, PrincipalID: "coord"},
	}
}

func (e *raceQualificationEnv) invoke(t *testing.T, tool, callID string, args map[string]any) (string, *tools.ToolInvocationOut, error) {
	t.Helper()
	var roster tools.TurnWorkerRoster
	if tool == InstructWorkerTool && e.ops != nil {
		aff, err := e.ops.Reader.SessionAffordances(t.Context(), e.coord, workerops.AffordanceScope{})
		testutil.FailErr(t, "observe worker roster", err)
		roster = tools.TurnWorkerRoster{Known: true, Rounds: aff.ObservedRounds}
	}
	return e.invokeWithRoster(t, tool, callID, args, roster)
}

func (e *raceQualificationEnv) invokeWithRoster(t *testing.T, tool, callID string, args map[string]any, roster tools.TurnWorkerRoster) (string, *tools.ToolInvocationOut, error) {
	t.Helper()
	effects := &tools.ToolInvocationOut{}
	out, err := e.reg.Run(t.Context(), tool, args, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: callID},
		Source:   tools.InvocationSource{ActiveRootID: "root-id", Roots: e.roots},
		Turn:     tools.InvocationTurn{TurnWorkerRoster: roster},
		Effects:  tools.InvocationEffects{Out: effects},
	})
	return out, effects, err
}

func (e *raceQualificationEnv) insertChildSession(t *testing.T, childID, agent string) {
	t.Helper()
	now := timelayout.Format(time.Now().UTC())
	_, err := e.sqlDB.ExecContext(t.Context(), `INSERT INTO sessions (id, project_id, owner_person_id, posture, status, parent_session_id, agent_type, created_at, activity_at, updated_at, root_session_id, mode)
		VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', 'coord', ?, ?, ?, ?, 'coord', NULL)`, childID, testdbseed.DefaultProjectID, agent, now, now, now)
	testutil.FailErr(t, "insert child "+childID, err)
}

func (e *raceQualificationEnv) claimAndBranch(t *testing.T, jobID, childID string) *api.WorkerTask {
	t.Helper()
	claimed, err := e.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "qual", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim "+jobID, err)
	if claimed == nil || claimed.ID != jobID {
		t.Fatalf("claimed = %+v, want %s", claimed, jobID)
	}
	if claimed.ChildSessionID == "" && childID != "" {
		testutil.FailErr(t, "bind child", e.queue.store.SetChildSessionID(t.Context(), jobID, childID))
		claimed.ChildSessionID = childID
	}
	branched, err := e.queue.Branches.ClaimWorkerBranch(t.Context(), jobID)
	testutil.FailErr(t, "claim branch "+jobID, err)
	branched.ClaimToken = claimed.ClaimToken
	return branched
}

func lanePrimaryDir(t *testing.T, branchRoot string) string {
	t.Helper()
	refs, err := workspace.BranchRootRefs(branchRoot)
	testutil.FailErr(t, "branch root refs", err)
	for _, r := range refs {
		if r.ID == "root-id" || r.IsPrimary {
			return r.Path
		}
	}
	if _, err := os.Stat(filepath.Join(branchRoot, "main.go")); err == nil {
		return branchRoot
	}
	t.Fatalf("primary root not found in %s", branchRoot)
	return ""
}

func TestSerializedPromotionAndActiveExecutionRaces(t *testing.T) {
	e := newRaceQualificationEnv(t)
	e.insertChildSession(t, "child-fixer", "implementer")

	_, effects1, err := e.invoke(t, "task", "start-fixer", map[string]any{
		"name": "fixer", "agent_type": "implementer", "scope": map[string]any{"mode": "write"},
		"brief": map[string]any{"goal": "Fix main.go", "done_when": []any{"main.go updated"}},
	})
	testutil.FailErr(t, "start fixer", err)
	job1 := e.claimAndBranch(t, effects1.Dispatch.WorkerID, "child-fixer")
	lane1Dir := lanePrimaryDir(t, job1.WorkspaceRoot)
	testutil.FailErr(t, "edit v1", os.WriteFile(filepath.Join(lane1Dir, "main.go"), []byte("package main\n// v1\n"), 0o644))

	won, err := e.queue.Complete(t.Context(), job1, api.WorkerResult{
		Status:           "complete",
		Summary:          "wrote v1",
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"main.go"}},
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete job 1", err)
	if !won {
		t.Fatal("job 1 completion lost claim")
	}
	testutil.FailErr(t, "deliver job 1", e.queue.MarkOutcomeDelivered(t.Context(), job1.ID))
	names1, ok, err := e.records.NamesByJob(t.Context(), job1.ID)
	testutil.FailErr(t, "names job 1", err)
	if !ok || names1.Handle == "" {
		t.Fatalf("missing result handle for job 1: %+v", names1)
	}

	// promote_overlay enters first and pauses inside idle lane refresh;
	// concurrent instruct_worker waits on the worker lock and runs on generation 2.
	enterRefresh := make(chan struct{})
	exitRefresh := make(chan struct{})
	e.workspaces.mu.Lock()
	e.workspaces.enterGate = enterRefresh
	e.workspaces.exitGate = exitRefresh
	e.workspaces.mu.Unlock()

	var promoteErr error
	promoteDone := make(chan struct{})
	go func() {
		defer close(promoteDone)
		_, _, promoteErr = e.invoke(t, "promote_overlay", "promote-r1", map[string]any{"overlay_id": names1.Handle})
	}()
	select {
	case <-enterRefresh:
	case <-promoteDone:
		t.Fatalf("promote_overlay exited before refresh: %v", promoteErr)
	}

	instructDone := make(chan struct{})
	var instructOut string
	var instructEffects *tools.ToolInvocationOut
	var instructErr error
	go func() {
		defer close(instructDone)
		instructOut, instructEffects, instructErr = e.invoke(t, InstructWorkerTool, "instruct-r2", map[string]any{
			"worker": "fixer", "instructions": "now add v2",
		})
	}()
	// promote_overlay already holds the lock, so only instruct_worker can stand in lockWorker.
	testutil.WaitFor(t, "instruct_worker waits for the worker lock or passes it", func() bool {
		select {
		case <-instructDone:
			return true
		default:
		}
		stacks := make([]byte, 1<<20)
		stacks = stacks[:runtime.Stack(stacks, true)]
		return bytes.Contains(stacks, []byte("workerops.(*Service).lockWorker"))
	})
	select {
	case <-instructDone:
		t.Fatal("instruct_worker bypassed in-flight promote_overlay lock")
	default:
	}
	close(exitRefresh)
	testutil.AwaitClosed(t, "promote_overlay finished", promoteDone)
	testutil.AwaitClosed(t, "instruct_worker finished", instructDone)
	testutil.FailErr(t, "promote r1", promoteErr)
	testutil.FailErr(t, "instruct r2", instructErr)

	var receipt2 map[string]any
	testutil.FailErr(t, "decode r2", json.Unmarshal([]byte(instructOut), &receipt2))
	if receipt2["outcome"] != string(api.WorkerInstructOutcomeStarted) || receipt2["round"] != float64(2) {
		t.Fatalf("round 2 receipt = %s", instructOut)
	}
	job2 := e.claimAndBranch(t, instructEffects.Dispatch.WorkerID, "")
	if job2.WorkspaceRoot == job1.WorkspaceRoot {
		t.Fatalf("round 2 reused pre-promotion lane %s", job2.WorkspaceRoot)
	}
	lane2Dir := lanePrimaryDir(t, job2.WorkspaceRoot)
	gotMain, err := os.ReadFile(filepath.Join(lane2Dir, "main.go"))
	testutil.FailErr(t, "read lane 2 main.go", err)
	if string(gotMain) != "package main\n// v1\n" {
		t.Fatalf("lane 2 main.go = %q, want landed v1", string(gotMain))
	}

	// Deliver R2, then admit R3 first: promoting or rejecting R2 is refused with active-execution conflict.
	testutil.FailErr(t, "edit v2", os.WriteFile(filepath.Join(lane2Dir, "main.go"), []byte("package main\n// v2\n"), 0o644))
	won, err = e.queue.Complete(t.Context(), job2, api.WorkerResult{
		Status:           "complete",
		Summary:          "wrote v2",
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"main.go"}},
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete job 2", err)
	if !won {
		t.Fatal("job 2 completion lost claim")
	}
	testutil.FailErr(t, "deliver job 2", e.queue.MarkOutcomeDelivered(t.Context(), job2.ID))
	names2, _, err := e.records.NamesByJob(t.Context(), job2.ID)
	testutil.FailErr(t, "names job 2", err)

	_, _, err = e.invoke(t, InstructWorkerTool, "instruct-r3", map[string]any{
		"worker": "fixer", "instructions": "also add extra.go",
	})
	testutil.FailErr(t, "instruct r3", err)

	// R3 is running/unsettled: rejecting or shelving R2 is refused while R3 is active
	// (promoting a settled checkpoint while a later round runs is admitted).
	_, _, err = e.invoke(t, "reject_overlay", "reject-while-working", map[string]any{"overlay_id": names2.Handle})
	wantReject(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	_, _, err = e.invoke(t, ShelveOverlayTool, "shelve-while-working", map[string]any{"overlay_id": names2.Handle, "reason": "wait"})
	wantReject(t, err, "RESULT_CHANGES_NOT_ADMITTED")
	_, err = e.merge.RejectOverlay(t.Context(), "coord", job2.ID, "discard")
	wantReject(t, err, policycode.OverlayRejectWorkerWorking.String())
}

func TestRejectionResetAndConcurrentIdleInstructions(t *testing.T) {
	e := newRaceQualificationEnv(t)
	e.insertChildSession(t, "child-fixer", "implementer")

	_, effects1, err := e.invoke(t, "task", "start-fixer", map[string]any{
		"name": "fixer", "agent_type": "implementer", "scope": map[string]any{"mode": "write"},
		"brief": map[string]any{"goal": "Fix main.go", "done_when": []any{"main.go updated"}},
	})
	testutil.FailErr(t, "start fixer", err)
	job1 := e.claimAndBranch(t, effects1.Dispatch.WorkerID, "child-fixer")
	lane1Dir := lanePrimaryDir(t, job1.WorkspaceRoot)
	testutil.FailErr(t, "edit v1", os.WriteFile(filepath.Join(lane1Dir, "main.go"), []byte("package main\n// v1\n"), 0o644))
	won, err := e.queue.Complete(t.Context(), job1, api.WorkerResult{
		Status:           "complete",
		Summary:          "wrote v1",
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"main.go"}},
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete job 1", err)
	if !won {
		t.Fatal("job 1 completion lost claim")
	}
	testutil.FailErr(t, "deliver job 1", e.queue.MarkOutcomeDelivered(t.Context(), job1.ID))
	names1, _, err := e.records.NamesByJob(t.Context(), job1.ID)
	testutil.FailErr(t, "names job 1", err)
	_, _, err = e.invoke(t, "promote_overlay", "promote-r1", map[string]any{"overlay_id": names1.Handle})
	testutil.FailErr(t, "promote r1", err)

	_, effects2, err := e.invoke(t, InstructWorkerTool, "instruct-r2", map[string]any{
		"worker": "fixer", "instructions": "write v2",
	})
	testutil.FailErr(t, "instruct r2", err)
	job2 := e.claimAndBranch(t, effects2.Dispatch.WorkerID, "")
	lane2Dir := lanePrimaryDir(t, job2.WorkspaceRoot)
	testutil.FailErr(t, "edit v2", os.WriteFile(filepath.Join(lane2Dir, "main.go"), []byte("package main\n// v2\n"), 0o644))
	won, err = e.queue.Complete(t.Context(), job2, api.WorkerResult{
		Status:           "complete",
		Summary:          "wrote v2",
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"main.go"}},
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete job 2", err)
	if !won {
		t.Fatal("job 2 completion lost claim")
	}
	testutil.FailErr(t, "deliver job 2", e.queue.MarkOutcomeDelivered(t.Context(), job2.ID))

	_, effects3, err := e.invoke(t, InstructWorkerTool, "instruct-r3", map[string]any{
		"worker": "fixer", "instructions": "also add extra.go",
	})
	testutil.FailErr(t, "instruct r3", err)
	job3 := e.claimAndBranch(t, effects3.Dispatch.WorkerID, "")
	lane3Dir := lanePrimaryDir(t, job3.WorkspaceRoot)
	testutil.FailErr(t, "write extra.go", os.WriteFile(filepath.Join(lane3Dir, "extra.go"), []byte("package main\n"), 0o644))
	won, err = e.queue.Complete(t.Context(), job3, api.WorkerResult{
		Status:           "complete",
		Summary:          "added extra.go",
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"main.go", "extra.go"}},
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete job 3", err)
	if !won {
		t.Fatal("job 3 completion lost claim")
	}
	testutil.FailErr(t, "deliver job 3", e.queue.MarkOutcomeDelivered(t.Context(), job3.ID))
	names3, _, err := e.records.NamesByJob(t.Context(), job3.ID)
	testutil.FailErr(t, "names job 3", err)

	_, _, err = e.invoke(t, "reject_overlay", "reject-r3", map[string]any{"overlay_id": names3.Handle, "reason": "start clean"})
	testutil.FailErr(t, "reject r3", err)

	affBeforeDual, err := e.ops.Reader.SessionAffordances(t.Context(), e.coord, workerops.AffordanceScope{})
	testutil.FailErr(t, "observe roster before dual instruct", err)
	dualRoster := tools.TurnWorkerRoster{Known: true, Rounds: affBeforeDual.ObservedRounds}

	var wg sync.WaitGroup
	startedCount := 0
	staleCount := 0
	var r4Dispatch *api.WorkerDispatch
	var mu sync.Mutex
	for i, text := range []string{"fresh approach part A", "fresh approach part B"} {
		wg.Add(1)
		go func(idx int, body string) {
			defer wg.Done()
			raw, eff, callErr := e.invokeWithRoster(t, InstructWorkerTool, "dual-"+string(rune('a'+idx)), map[string]any{
				"worker": "fixer", "instructions": body,
			}, dualRoster)
			if callErr != nil {
				var staleErr *toolrejection.ToolReject
				if !errors.As(callErr, &staleErr) || staleErr.Code != policycode.InstructWorkerStaleRound || !staleErr.BeforeEffect || staleErr.Data["reason"] != string(workerops.StaleRoundChanged) {
					t.Errorf("dual instruct %d unexpected err: %v", idx, callErr)
					return
				}
				mu.Lock()
				staleCount++
				mu.Unlock()
				return
			}
			var parsed map[string]any
			testutil.FailErr(t, "decode dual", json.Unmarshal([]byte(raw), &parsed))
			mu.Lock()
			if parsed["outcome"] == string(api.WorkerInstructOutcomeStarted) {
				startedCount++
			}
			if eff.Dispatch != nil {
				r4Dispatch = eff.Dispatch
			}
			mu.Unlock()
		}(i, text)
	}
	wg.Wait()
	if startedCount != 1 || staleCount != 1 || r4Dispatch == nil {
		t.Fatalf("concurrent idle instructions started=%d stale=%d dispatch=%v, want 1/1/non-nil", startedCount, staleCount, r4Dispatch)
	}

	job4 := e.claimAndBranch(t, r4Dispatch.WorkerID, "")
	lane4Dir := lanePrimaryDir(t, job4.WorkspaceRoot)
	if _, statErr := os.Stat(filepath.Join(lane4Dir, "extra.go")); !os.IsNotExist(statErr) {
		t.Fatalf("reset lane retained rejected extra.go: %v", statErr)
	}
	gotPrimaryMain, err := os.ReadFile(filepath.Join(e.primary, "main.go"))
	testutil.FailErr(t, "read primary main.go", err)
	if string(gotPrimaryMain) != "package main\n// v1\n" {
		t.Fatalf("primary main.go = %q, want landed v1", string(gotPrimaryMain))
	}
	gotResetMain, err := os.ReadFile(filepath.Join(lane4Dir, "main.go"))
	testutil.FailErr(t, "read reset main.go", err)
	if string(gotResetMain) != "package main\n// v2\n" {
		t.Fatalf("reset lane main.go = %q, want unrejected r2 v2", string(gotResetMain))
	}
}

func TestPromotionRefreshFailureHoldAndClosedWorkerCallback(t *testing.T) {
	e := newRaceQualificationEnv(t)
	e.insertChildSession(t, "child-lane", "implementer")

	_, eff1, err := e.invoke(t, "task", "start-lane", map[string]any{
		"name": "builder", "agent_type": "implementer", "scope": map[string]any{"mode": "write"},
		"brief": map[string]any{"goal": "Build feature", "done_when": []any{"feature built"}},
	})
	testutil.FailErr(t, "start builder", err)
	job1 := e.claimAndBranch(t, eff1.Dispatch.WorkerID, "child-lane")
	lane1Dir := lanePrimaryDir(t, job1.WorkspaceRoot)
	testutil.FailErr(t, "write feature.go", os.WriteFile(filepath.Join(lane1Dir, "feature.go"), []byte("package main\n"), 0o644))
	won, err := e.queue.Complete(t.Context(), job1, api.WorkerResult{
		Status:           "complete",
		Summary:          "added feature.go",
		ChangeReport:     &api.WorkerChangeReport{ChangedPaths: []string{"feature.go"}},
		CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
	})
	testutil.FailErr(t, "complete job 1", err)
	if !won {
		t.Fatal("complete lost claim")
	}
	testutil.FailErr(t, "deliver job 1", e.queue.MarkOutcomeDelivered(t.Context(), job1.ID))

	// Inject workspace preparation failure during promote_overlay's idle refresh:
	// promotion still commits landed files, surfaces Error, and next round retries preparation only.
	e.workspaces.mu.Lock()
	e.workspaces.failErr = errors.New("disk full during refresh")
	e.workspaces.mu.Unlock()

	mergedOut, err := e.merge.PromoteOverlay(t.Context(), "coord", job1.ID, api.PromoteOverlayInput{})
	testutil.FailErr(t, "promote with refresh failure", err)
	if mergedOut.Status != api.WorkerMergeStatusMerged || mergedOut.Error == "" {
		t.Fatalf("merge result = %+v, want merged status with refresh error recorded", mergedOut)
	}
	if _, statErr := os.Stat(filepath.Join(e.primary, "feature.go")); statErr != nil {
		t.Fatalf("landed file missing on primary after refresh failure: %v", statErr)
	}

	// A workspace that needs recovery takes no new round.
	e.laneState.mu.Lock()
	e.laneState.recover = true
	e.laneState.mu.Unlock()
	_, _, err = e.invoke(t, InstructWorkerTool, "instruct-held", map[string]any{
		"worker": "builder", "instructions": "continue while recovering",
	})
	wantReject(t, err, "INSTRUCT_WORKER_RECOVERING")

	// Once recovered, the workspace fault still holds ClaimWorkerBranch without losing landed state;
	// clearing workspace fault lets ClaimWorkerBranch retry preparation only and succeed.
	e.laneState.mu.Lock()
	e.laneState.recover = false
	e.laneState.mu.Unlock()

	_, eff2, err := e.invoke(t, InstructWorkerTool, "instruct-retry", map[string]any{
		"worker": "builder", "instructions": "add tests for feature.go",
	})
	testutil.FailErr(t, "instruct r2", err)
	claimed2, err := e.queue.ClaimNext(t.Context(), ClaimRequest{ProjectID: testdbseed.DefaultProjectID, ClaimedBy: "qual", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim r2", err)
	if _, branchErr := e.queue.Branches.ClaimWorkerBranch(t.Context(), claimed2.ID); branchErr == nil {
		t.Fatal("ClaimWorkerBranch succeeded while workspace fault remained active")
	}

	e.workspaces.mu.Lock()
	e.workspaces.failErr = nil
	e.workspaces.mu.Unlock()

	branched2, err := e.queue.Branches.ClaimWorkerBranch(t.Context(), eff2.Dispatch.WorkerID)
	testutil.FailErr(t, "retry branch preparation", err)
	if branched2.WorkspaceRoot == job1.WorkspaceRoot {
		t.Fatalf("retried preparation kept stale lane %s", branched2.WorkspaceRoot)
	}
	if _, statErr := os.Stat(filepath.Join(lanePrimaryDir(t, branched2.WorkspaceRoot), "feature.go")); statErr != nil {
		t.Fatalf("refreshed lane missing landed feature.go: %v", statErr)
	}

	// Late preparation callback on a closed worker is ignored and evicts the orphan branch.
	w, err := e.records.Resolve(t.Context(), e.coord, "builder")
	testutil.FailErr(t, "resolve builder", err)
	won, err = e.queue.Fail(t.Context(), &api.WorkerTask{ID: claimed2.ID, ClaimToken: claimed2.ClaimToken}, errors.New("session lost"))
	if err != nil || !won {
		t.Fatalf("fail r2: won=%v err=%v", won, err)
	}
	_, err = e.records.Close(t.Context(), e.coord, workerrecords.Op{ID: "close-builder"}, w.ID, "session_unusable")
	testutil.FailErr(t, "close builder", err)

	prepBefore, okBefore, err := e.records.LatestPreparation(t.Context(), e.coord, w.ID)
	testutil.FailErr(t, "latest prep before", err)
	_, refreshed, err := e.lanes.Lanes.RefreshIdle(t.Context(), workerlane.Request{
		Actor: e.coord, Op: workerrecords.Op{ID: "late-prep"}, WorkerID: w.ID,
		Facts: workerlane.Facts{Write: true, HasLane: true, LaneLanded: true},
		Roots: e.roots, ActiveRootID: "root-id",
	})
	if err != nil || refreshed {
		t.Fatalf("late idle refresh on closed worker = (refreshed=%v, err=%v), want (false, nil)", refreshed, err)
	}
	_, admitErr := e.lanes.Lanes.Admit(t.Context(), workerlane.Request{
		Actor: e.coord, Op: workerrecords.Op{ID: "late-admit"}, WorkerID: w.ID,
		Facts: workerlane.Facts{Write: true, HasLane: true, LaneLanded: true},
		Roots: e.roots, ActiveRootID: "root-id",
	})
	if !errors.Is(admitErr, workerlane.ErrClosed) {
		t.Fatalf("late admit on closed worker = %v, want ErrClosed", admitErr)
	}
	prepAfter, okAfter, err := e.records.LatestPreparation(t.Context(), e.coord, w.ID)
	testutil.FailErr(t, "latest prep after", err)
	if okAfter != okBefore || prepAfter != prepBefore {
		t.Fatalf("closed worker recorded late preparation: before=%+v after=%+v", prepBefore, prepAfter)
	}
}

func TestBlockingQuestionStopLineageAndOrdinaryPathContracts(t *testing.T) {
	e := newRaceQualificationEnv(t)
	e.insertChildSession(t, "child-asker", "implementer")
	e.insertChildSession(t, "child-sibling", "implementer")

	_, askEff, err := e.invoke(t, "task", "start-asker", map[string]any{
		"name": "asker", "agent_type": "implementer", "scope": map[string]any{"mode": "write"},
		"brief": map[string]any{"goal": "Check caller encoding", "done_when": []any{"encoding fixed"}},
	})
	testutil.FailErr(t, "start asker", err)
	_, sibEff, err := e.invoke(t, "task", "start-sibling", map[string]any{
		"name": "sibling", "agent_type": "implementer", "scope": map[string]any{"mode": "write"},
		"brief": map[string]any{"goal": "Independent fix", "done_when": []any{"done"}},
	})
	testutil.FailErr(t, "start sibling", err)

	askJob := e.claimAndBranch(t, askEff.Dispatch.WorkerID, "child-asker")
	sibJob := e.claimAndBranch(t, sibEff.Dispatch.WorkerID, "child-sibling")

	// Suspend askJob on a blocking question: round stays unsettled, zero terminal results fabricated.
	if _, putErr := e.decisions.Put(t.Context(), api.WorkerDecisionRequest{
		ChildSessionID: "child-asker", WorkerID: askJob.ID, Question: "UTF-8 or Latin-1?",
	}); putErr != nil {
		testutil.FailErr(t, "put decision", putErr)
	}
	won, err := e.queue.Complete(t.Context(), askJob, api.WorkerResult{Status: "needs_decision", Summary: "Waiting for decision"})
	testutil.FailErr(t, "suspend askJob", err)
	if !won {
		t.Fatal("suspend lost claim")
	}
	round, ok, err := e.records.RoundByJob(t.Context(), askJob.ID)
	testutil.FailErr(t, "round by job", err)
	if !ok || round.SettledAt != "" || round.ResultID != "" {
		t.Fatalf("suspended round settled or fabricated result: %+v", round)
	}

	// Unshown question is refused with DECISION_NOT_SHOWN; instruct_worker while asking is refused.
	e.shown.hidden[askJob.ID] = true
	_, _, err = e.invoke(t, "answer_decision", "ans-hidden", map[string]any{"worker": "asker", "answer": "UTF-8"})
	wantReject(t, err, policycode.DecisionNotShown.String())
	_, _, err = e.invoke(t, InstructWorkerTool, "instruct-while-asking", map[string]any{"worker": "asker", "instructions": "guess UTF-8"})
	wantReject(t, err, "INSTRUCT_WORKER_ASKING")

	// Shown question resumes the same job; second answer in the same batch is refused.
	delete(e.shown.hidden, askJob.ID)
	_, _, err = e.invoke(t, "answer_decision", "ans-ok", map[string]any{"worker": "asker", "answer": "Use UTF-8 everywhere"})
	testutil.FailErr(t, "answer asking worker", err)
	_, _, err = e.invoke(t, "answer_decision", "ans-twice", map[string]any{"worker": "asker", "answer": "Actually Latin-1"})
	wantReject(t, err, policycode.DecisionNotFound.String())

	resumed, ok := e.queue.reads.Get(askJob.ID)
	if !ok || resumed.Status != api.WorkerStatusPending {
		t.Fatalf("resumed job = %+v, want same job pending again", resumed)
	}
	if n := countJobs(t, e.sqlDB); n != 2 {
		t.Fatalf("answer_decision created competing job: count=%d, want 2", n)
	}

	// Stopping asker cancels only asker's lineage; sibling's running job and lane stay untouched.
	_, _, err = e.invoke(t, "worker_cancel", "stop-asker", map[string]any{"worker": "asker", "reason": "no longer needed"})
	testutil.FailErr(t, "cancel asker", err)
	sibAfter, ok := e.queue.reads.Get(sibJob.ID)
	if !ok || sibAfter.Status != api.WorkerStatusRunning {
		t.Fatalf("sibling disturbed by cancelling asker: %+v", sibAfter)
	}

	// Stale/unknown result handle returns structured recovery facts.
	_, _, err = e.invoke(t, "promote_overlay", "stale-handle", map[string]any{"overlay_id": "result-nonexistent"})
	wantReject(t, err, "RESULT_HANDLE_UNKNOWN")
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Data["overlay_id"] != "result-nonexistent" {
		t.Fatalf("unknown handle reject data = %+v", reject)
	}

	assertCollaborationSchemasExcludeInternalTokens(t)
}

func assertCollaborationSchemasExcludeInternalTokens(t *testing.T) {
	t.Helper()
	nativeCfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native manifest", err)
	schemas, err := extpacks.LoadEffectiveRegistrySchemas(extpackstest.StockCatalog(t))
	testutil.FailErr(t, "load stock schemas", err)
	collabTools := []string{
		"task", "instruct_worker", "answer_decision", "worker_cancel",
		"promote_overlay", "reject_overlay", "shelve_overlay", "preview_overlay",
		"message_coordinator", "request_decision", "complete_leg",
	}
	forbiddenParams := []string{"round_ordinal", "claim_token", "cursor", "page_token", "revision"}
	for _, name := range collabTools {
		entry, ok := schemas.Tools[name]
		if !ok {
			t.Fatalf("missing collaboration tool %s in stock catalog", name)
		}
		if nativeCfg.ApprovalReversibility[name] == "" || nativeCfg.Owner[name] == "" {
			t.Fatalf("tool %s missing single owner or approval reversibility", name)
		}
		raw, err := json.Marshal(entry.Schema)
		testutil.FailErr(t, "marshal params "+name, err)
		var params struct {
			Properties map[string]any `json:"properties"`
		}
		_ = json.Unmarshal(raw, &params)
		for _, forbidden := range forbiddenParams {
			if _, exists := params.Properties[forbidden]; exists {
				t.Fatalf("collaboration tool %s exposes internal protocol field %q", name, forbidden)
			}
		}
	}
}

func TestPreviewOverlayAdmitsPendingNoCheckpointAndRunningSuccessor(t *testing.T) {
	t.Run("settled_pending_without_checkpoint", func(t *testing.T) {
		e := newRaceQualificationEnv(t)
		e.queue.Branches.SetWorkerLanes(nil)
		e.queue.Branches.SetWorkerWorkspaceManager(earlierFormatBranches{e.workspaces.Manager})
		e.insertChildSession(t, "child-mat", "implementer")
		_, eff, err := e.invoke(t, "task", "start-mat", map[string]any{
			"name": "mat", "agent_type": "implementer", "scope": map[string]any{"mode": "write"},
			"brief": map[string]any{"goal": "Edit main.go", "done_when": []any{"main.go updated"}},
		})
		testutil.FailErr(t, "start mat", err)
		job1 := e.claimAndBranch(t, eff.Dispatch.WorkerID, "child-mat")
		testutil.FailErr(t, "edit main.go", os.WriteFile(filepath.Join(job1.WorkspaceRoot, "main.go"), []byte("package main\n// mat\n"), 0o600))
		won, err := e.queue.Complete(t.Context(), job1, api.WorkerResult{
			Status:           "complete",
			Summary:          "wrote mat",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		})
		if err != nil || !won {
			t.Fatalf("complete mat: won=%v err=%v", won, err)
		}
		round1, ok, err := e.records.RoundByJob(t.Context(), job1.ID)
		testutil.FailErr(t, "RoundByJob", err)
		if !ok || round1.CheckpointID != "" {
			t.Fatalf("materialized round = %+v (ok=%v), want empty checkpoint_id", round1, ok)
		}
		names, ok, err := e.records.NamesByJob(t.Context(), job1.ID)
		testutil.FailErr(t, "NamesByJob", err)
		if !ok || names.Handle == "" {
			t.Fatalf("NamesByJob = %+v (ok=%v)", names, ok)
		}
		_, _, err = e.invoke(t, "preview_overlay", "preview-no-cp", map[string]any{"overlay_id": names.Handle})
		testutil.FailErr(t, "preview_overlay without checkpoint", err)
	})

	t.Run("settled_with_checkpoint_while_later_round_running", func(t *testing.T) {
		e := newRaceQualificationEnv(t)
		e.insertChildSession(t, "child-run", "implementer")
		_, eff1, err := e.invoke(t, "task", "start-run", map[string]any{
			"name": "runner", "agent_type": "implementer", "scope": map[string]any{"mode": "write"},
			"brief": map[string]any{"goal": "Edit main.go", "done_when": []any{"main.go updated"}},
		})
		testutil.FailErr(t, "start runner", err)
		job1 := e.claimAndBranch(t, eff1.Dispatch.WorkerID, "child-run")
		laneDir := lanePrimaryDir(t, job1.WorkspaceRoot)
		testutil.FailErr(t, "edit v1", os.WriteFile(filepath.Join(laneDir, "main.go"), []byte("package main\n// v1\n"), 0o600))
		won, err := e.queue.Complete(t.Context(), job1, api.WorkerResult{
			Status:           "complete",
			Summary:          "wrote v1",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		})
		if err != nil || !won {
			t.Fatalf("complete r1: won=%v err=%v", won, err)
		}
		testutil.FailErr(t, "deliver r1", e.queue.MarkOutcomeDelivered(t.Context(), job1.ID))
		names1, ok, err := e.records.NamesByJob(t.Context(), job1.ID)
		testutil.FailErr(t, "NamesByJob r1", err)
		if !ok || names1.Handle == "" {
			t.Fatalf("NamesByJob r1 = %+v (ok=%v)", names1, ok)
		}
		_, eff2, err := e.invoke(t, InstructWorkerTool, "instruct-r2", map[string]any{
			"worker": "runner", "instructions": "continue working",
		})
		testutil.FailErr(t, "instruct r2", err)
		_ = e.claimAndBranch(t, eff2.Dispatch.WorkerID, "child-run")
		_, _, err = e.invoke(t, "preview_overlay", "preview-while-running", map[string]any{"overlay_id": names1.Handle})
		testutil.FailErr(t, "preview_overlay on r1 while r2 is actively running", err)
	})
}
