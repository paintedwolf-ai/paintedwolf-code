package turnsettlement_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/batchcontrol"
	"github.com/lycaon/lycaon/internal/session/closeouts"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/promptstate"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/turnguards"
	"github.com/lycaon/lycaon/internal/session/turnsettlement"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type replayGate struct{}

func (replayGate) InProgress(context.Context, string) bool { return false }

type replayProfiles struct{}

func (replayProfiles) PromptToolProfile(context.Context, *api.Session) (string, error) {
	return "full", nil
}

type replayFeedback struct{}

func (replayFeedback) RenderResult(_ context.Context, _ string, res *oar.PipelineResult) (*guidance.Refusal, bool, error) {
	if res == nil || res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
		return nil, false, nil
	}
	return guidance.NewRefusal(res.Decision.Code, res.Decision.Code), true, nil
}

func (replayFeedback) DeliverPostToolResult(_ context.Context, _ string, output string, _ *oar.PipelineResult) (string, guidance.ToolResultFacts) {
	return output, guidance.ToolResultFacts{}
}

type replayWorkflowRuns struct {
	f *replayFixture
}

func (r replayWorkflowRuns) ActiveBySession(context.Context, string) (*api.WorkflowRun, error) {
	return &api.WorkflowRun{
		ID:           r.f.workflowRunID,
		Status:       api.WorkflowRunStatusRunning,
		CurrentPhase: r.f.workflowPhaseID,
	}, nil
}

func (r replayWorkflowRuns) GetScaffoldVars(context.Context, string) (map[string]any, error) {
	if r.f.pendingUserAsk {
		return map[string]any{
			"user_feedback": map[string]any{
				r.f.workflowPhaseID: map[string]any{"pending": true},
			},
		}, nil
	}
	return map[string]any{}, nil
}

type replayWorkflowApprovals struct {
	f *replayFixture
}

func (a replayWorkflowApprovals) HumanApprovalAwaiting(context.Context, string) (bool, error) {
	return a.f.humanApproval, nil
}

type replayWorkflowObligations struct{}

func (replayWorkflowObligations) HostObligationHeld(context.Context, string) (bool, error) {
	return false, nil
}

func (replayWorkflowObligations) HostObligationHoldKinds(context.Context, string) []string {
	return nil
}

type replayWorkerJobs struct {
	queue *worker.SQLQueue
}

func (j replayWorkerJobs) Get(id string) (*api.WorkerTask, bool) {
	return j.queue.Get(id)
}

type replayFixture struct {
	t            *testing.T
	sessionStore *store.Repositories
	sqlDB        *db.Store
	projectID    string
	workspaceDir string
	rootID       string
	sess         *api.Session
	actor        workerrecords.Actor

	queue         *worker.SQLQueue
	records       *workerrecords.Store
	opsReader     workerops.Reader
	progressStore *progress.SQLStore
	workerState   *workeroutcomes.State
	awaitDB       *awaitstore.Store
	watchDB       *watch.Store
	clock         *testutil.FakeClock
	rt            *coordinator.Runtime
	reg           *tools.DefaultRegistry
	guards        *turnguards.Service
	settlement    *turnsettlement.Service

	resumeCh        chan loopwake.WaitDelivery
	pendingUserAsk  bool
	humanApproval   bool
	workflowRunID   string
	workflowPhaseID string
}

func newReplayFixture(t *testing.T, name string) *replayFixture {
	t.Helper()
	ctx := t.Context()
	projectID := testdbseed.DefaultProjectID
	sessionStore := storetest.New(t, projectID)
	sqlDB, ok := sessionStore.DB().(*db.Store)
	if !ok {
		t.Fatal("expected *db.Store from storetest.New")
	}
	workspaceDir := t.TempDir()
	rootID := testdbseed.InsertProjectRoot(t, sqlDB, projectID, workspaceDir)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectID)
	testutil.FailErr(t, "create session "+name, err)
	testutil.FailErr(t, "mark session busy", sessionStore.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	runID := "run-" + name
	testdbseed.InsertWorkflowRun(t, sqlDB, runID, sess.ID, projectID)

	f := &replayFixture{
		t:               t,
		sessionStore:    sessionStore,
		sqlDB:           sqlDB,
		projectID:       projectID,
		workspaceDir:    workspaceDir,
		rootID:          rootID,
		sess:            sess,
		clock:           testutil.NewFakeClock(time.Date(2026, 12, 13, 2, 0, 0, 0, time.UTC)),
		workflowRunID:   runID,
		workflowPhaseID: "investigate",
		actor: workerrecords.Actor{
			SessionID:   sess.ID,
			Role:        workerrecords.RoleCoordinator,
			PrincipalID: sess.ID,
		},
	}
	f.mountHostServices()
	return f
}

// mountHostServices constructs fresh in-memory host services over the durable
// SQLite store, modeling both initial boot and cold restart recovery.
func (f *replayFixture) mountHostServices() {
	t := f.t
	t.Helper()
	testutil.FailErr(t, "install anchors", anchorcatalog.InstallBundled())
	loader, err := oar.NewLoader(filepath.Join("..", "..", "..", "..", "schemas"))
	testutil.FailErr(t, "oar.NewLoader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "oar.LoadEffectivePolicy", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorCoordinatorCloseoutCheck)

	svcs := worker.NewSQLServices(f.sqlDB, 8)
	f.queue = svcs.Queue
	f.records = workerrecords.New(f.sqlDB)
	f.opsReader = workerops.NewReader(f.records, replayWorkerJobs{queue: f.queue}, nil, nil)
	f.progressStore = progress.NewSQLStore(f.sqlDB, f.sessionStore)
	f.workerState = workeroutcomes.NewState(workeroutcomes.StatePorts{
		Workers:         f.queue,
		WorkerFacts:     workeroutcomes.WorkerFactsPort{Records: f.records},
		WorkerEnabled:   true,
		SessionStore:    f.sessionStore.Sessions,
		TranscriptStore: f.sessionStore.Transcript,
		Progress:        f.progressStore,
	})
	f.awaitDB = &awaitstore.Store{DB: f.sqlDB}
	f.watchDB = watch.NewStore(f.sqlDB, f.clock, watch.ProjectRootAuthority(f.sqlDB))
	f.resumeCh = make(chan loopwake.WaitDelivery, 8)

	f.rt = coordinator.NewRuntime(coordinator.RuntimeDeps{})
	f.rt.CoordinatorLoop().SetDeps(loopwake.LoopDeps{
		GetSession: func(ctx context.Context, id string) (*api.Session, error) {
			return f.sessionStore.Sessions.Get(ctx, id)
		},
		ParentWorkerReading: func(ctx context.Context, s *api.Session) (workeroutcomes.ParentReading, error) {
			return f.workerState.ReadParent(ctx, s)
		},
		WorkflowSource: &loopwake.WorkflowDomains{
			Runs:        replayWorkflowRuns{f: f},
			Approvals:   replayWorkflowApprovals{f: f},
			Obligations: replayWorkflowObligations{},
		},
		RunWaitResume: func(_ context.Context, _ string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
			if delivery.Admitted != nil {
				_ = delivery.Admitted()
			}
			f.resumeCh <- delivery
			return &promptresult.Result{}, nil
		},
	})
	f.reg = tools.NewDefaultRegistry()
	err = loopwake.RegisterWaitTool(f.reg, f.rt.CoordinatorLoop().Subscriptions, loopwake.WaitToolDeps{
		Store:          f.awaitDB,
		Watches:        f.watchDB,
		RuntimeContext: t.Context(),
		WorkerKnown:    func(context.Context, string, string) bool { return true },
	})
	testutil.FailErr(t, "RegisterWaitTool", err)

	policy := policyfacts.New(replayProfiles{})
	policy.SetSources(nil, nil, nil, replayFeedback{}, nil)
	policy.SetPipeline(pipeline)
	closeoutSvc := closeouts.New(f.sessionStore.Sessions)
	f.workerState.SetProgress(f.progressStore)
	f.guards = turnguards.New(f.sessionStore.Sessions, policy, nil, nil, f.workerState, nil, nil, nil, nil, closeoutSvc, nil, nil)
	f.guards.SetProgress(f.progressStore)

	status := execution.NewStatus(f.sessionStore.Sessions, f.sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: events.NewMemoryHub()})
	f.settlement = turnsettlement.New(f.sessionStore.Sessions, replayGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	f.settlement.SetRuntime(f.rt)
	f.settlement.SetProgress(f.progressStore)
}

func (f *replayFixture) createWorker(name, childID string) workerrecords.Worker {
	f.t.Helper()
	now := f.clock.Now().UTC().Format(time.RFC3339Nano)
	_, err := f.sqlDB.ExecContext(f.t.Context(), `INSERT OR IGNORE INTO sessions (
		id, project_id, owner_person_id, posture, status, parent_session_id, created_at, activity_at, updated_at, root_session_id, mode
	) VALUES (?, ?, (SELECT id FROM people WHERE role = 'owner'), 'build', 'idle', ?, ?, ?, ?, ?, NULL)`,
		childID, f.projectID, f.sess.ID, now, now, now, f.sess.ID)
	testutil.FailErr(f.t, "seed child session "+childID, err)
	rec, err := f.records.CreateWorker(f.t.Context(), f.actor, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name:           name,
		AgentType:      "repo-researcher",
		ScopeMode:      "read",
		ChildSessionID: childID,
	})
	testutil.FailErr(f.t, "create worker "+name, err)
	return workerrecords.Worker{
		ID:             rec.WorkerID,
		Name:           rec.Name,
		ChildSessionID: childID,
		AgentType:      "repo-researcher",
		ScopeMode:      "read",
	}
}

func (f *replayFixture) admitRound(w workerrecords.Worker, jobID, opID string, status api.WorkerStatus) int64 {
	f.t.Helper()
	readScope := api.TaskScope{Mode: "read"}
	id, err := f.queue.Enqueue(f.t.Context(), api.WorkerTask{
		ID:              jobID,
		ProjectID:       f.projectID,
		ParentSessionID: f.sess.ID,
		ChildSessionID:  w.ChildSessionID,
		AgentType:       w.AgentType,
		Status:          status,
		ExecutionTarget: api.ExecutionTargetLocal,
		Scope:           &readScope,
		WorkspaceRootID: f.rootID,
		WorkspacePath:   f.workspaceDir,
		Prompt:          "synthetic task " + jobID,
		Brief:           "synthetic brief " + jobID,
	})
	testutil.FailErr(f.t, "enqueue "+jobID, err)
	if status != api.WorkerStatusPending {
		_, err = f.sqlDB.ExecContext(f.t.Context(), `UPDATE worker_jobs SET status = ? WHERE id = ?`, string(status), id)
		testutil.FailErr(f.t, "set status "+jobID, err)
	}
	round, err := f.records.AdmitRound(f.t.Context(), f.actor, workerrecords.Op{ID: opID}, w.ID, workerrecords.RoundSpec{
		JobID:           id,
		ExecutionTarget: "local",
	})
	testutil.FailErr(f.t, "admit round "+jobID, err)
	f.bumpParentGen()
	return round.Ordinal
}

func (f *replayFixture) settleRound(w workerrecords.Worker, ordinal int64, jobID, legStatus string, deliver bool) string {
	f.t.Helper()
	now := f.clock.Now().UTC().Format(time.RFC3339Nano)
	resultID := "res-" + jobID
	raw, err := json.Marshal(api.WorkerResult{
		Status:           string(api.WorkerStatusComplete),
		Summary:          "synthetic " + legStatus + " outcome",
		CompletionReport: &api.WorkerCompletionReport{LegStatus: legStatus, Brief: "synthetic " + legStatus},
	})
	testutil.FailErr(f.t, "marshal worker result", err)
	resStr := string(raw)
	_, err = f.sqlDB.ExecContext(f.t.Context(),
		`UPDATE worker_jobs SET status = ?, result_json = ?, completed_at = ? WHERE id = ?`,
		string(api.WorkerStatusComplete), resStr, now, jobID)
	testutil.FailErr(f.t, "update worker_jobs terminal "+jobID, err)
	_, err = f.sqlDB.ExecContext(f.t.Context(),
		`INSERT INTO worker_results(id, worker_job_id, status, result_json, error, created_at) VALUES(?, ?, ?, ?, '', ?)`,
		resultID, jobID, string(api.WorkerStatusComplete), resStr, now)
	testutil.FailErr(f.t, "insert worker_results "+jobID, err)
	_, err = f.sqlDB.ExecContext(f.t.Context(),
		`UPDATE worker_rounds SET settled_at = ? WHERE worker_id = ? AND ordinal = ?`,
		now, w.ID, ordinal)
	testutil.FailErr(f.t, "settle worker_rounds "+jobID, err)
	if deliver {
		testutil.FailErr(f.t, "mark delivered "+jobID, f.queue.MarkOutcomeDelivered(f.t.Context(), jobID))
	}
	f.bumpParentGen()
	return resultID
}

func (f *replayFixture) accountResult(resultID, opID string) {
	f.t.Helper()
	_, err := f.records.AccountResult(f.t.Context(), f.actor, workerrecords.Op{ID: opID}, resultID)
	testutil.FailErr(f.t, "account result "+resultID, err)
	f.bumpParentGen()
}

func (f *replayFixture) bumpParentGen() {
	f.t.Helper()
	_, err := f.sqlDB.ExecContext(f.t.Context(),
		`UPDATE sessions SET worker_generation = worker_generation + 1 WHERE id = ?`, f.sess.ID)
	testutil.FailErr(f.t, "bump parent worker_generation", err)
}

func (f *replayFixture) callWaitAllWorkersIdle(callID string) loopwake.WaitToolResult {
	f.t.Helper()
	out, err := f.reg.Run(f.t.Context(), "wait", map[string]any{
		"conditions": []any{map[string]any{"kind": "all_workers_idle"}},
		"timeout_ms": 600000,
		"reason":     "wait for all workers",
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:  f.sess.ID,
			ProjectID:  f.projectID,
			ToolCallID: callID,
			Agent:      "coordinator",
		},
	})
	testutil.FailErr(f.t, "wait all_workers_idle", err)
	var res loopwake.WaitToolResult
	testutil.FailErr(f.t, "unmarshal wait result", json.Unmarshal([]byte(out), &res))
	return res
}

func (f *replayFixture) awaitSingleWake(timeout time.Duration) loopwake.WaitDelivery {
	f.t.Helper()
	select {
	case d := <-f.resumeCh:
		return d
	case <-time.After(timeout):
		f.t.Fatal("timed out waiting for whole-set wake delivery")
		return loopwake.WaitDelivery{}
	}
}

func (f *replayFixture) promoteCompletionDraft(draftID, content string, disp *promptresult.EligibilityDisposition) error {
	f.t.Helper()
	ctx := f.t.Context()
	draft := api.Message{
		ID:          draftID,
		Role:        api.MessageRoleAssistant,
		Content:     content,
		Visibility:  api.MessageVisibilityInternal,
		DraftStatus: api.DraftStatusLive,
	}
	testutil.FailErr(f.t, "append draft "+draftID, f.sessionStore.Transcript.AppendMessages(ctx, f.sess.ID, draft))
	if disp == nil || !disp.AllowsOrdinaryCompletion() {
		return errors.New("report eligibility blocked")
	}
	promoter, ok := f.sessionStore.Transcript.(store.GuardedMessagePromoter)
	if !ok {
		f.t.Fatal("transcript store must implement GuardedMessagePromoter")
	}
	patch := draft
	patch.Visibility = api.MessageVisibilityTranscript
	patch.Kind = api.MessageKindCompletionReport
	patch.DraftStatus = api.DraftStatusCommitted
	_, err := promoter.PromoteMessageIfCurrent(ctx, f.sess.ID, draftID, patch, store.PromotionVersionGuard{
		WorkerGeneration: disp.WorkerGeneration,
		ProgressVersion:  disp.ProgressVersion,
		ProgressRootID:   f.sess.ID,
	})
	return err
}

func (f *replayFixture) countPublishedReports() int {
	f.t.Helper()
	msgs, err := f.sessionStore.Transcript.GetMessages(f.t.Context(), f.sess.ID)
	testutil.FailErr(f.t, "read transcript messages", err)
	count := 0
	for _, m := range msgs {
		if m.Visibility == api.MessageVisibilityTranscript && m.Kind == api.MessageKindCompletionReport {
			count++
		}
	}
	return count
}

func TestContinuityReplay_CaseA_CanonicalSevenWorkerReproduction(t *testing.T) {
	ctx := t.Context()
	f := newReplayFixture(t, "case-a")
	intentStart := f.clock.Now().UTC().Add(-time.Second)

	// 1. Seed 5-row plan and admit 7 read workers; park w7 on a running read.
	seeded := progresstest.SeedRows(t, f.progressStore, f.sess.ID,
		progress.RowSpec{Label: "Item 1"},
		progress.RowSpec{Label: "Item 2"},
		progress.RowSpec{Label: "Item 3"},
		progress.RowSpec{Label: "Item 4"},
		progress.RowSpec{Label: "Item 5"},
	)
	workers := make([]workerrecords.Worker, 7)
	jobIDs := make([]string, 7)
	resultIDs := make([]string, 7)
	for i := range 7 {
		workers[i] = f.createWorker(fmt.Sprintf("rev-%d", i+1), fmt.Sprintf("child-a-%d", i+1))
		status := api.WorkerStatusRunning
		if i == 6 {
			status = api.WorkerStatusWaiting // Parked on running read (0 occupied slots).
		}
		jobIDs[i] = fmt.Sprintf("job-a-r1-%d", i+1)
		f.admitRound(workers[i], jobIDs[i], "admit-"+jobIDs[i], status)
	}
	// Settle 1 complete (w1) + 5 partial (w2..w6); leave w7 parked.
	resultIDs[0] = f.settleRound(workers[0], 1, jobIDs[0], "complete", true)
	for i := 1; i < 6; i++ {
		resultIDs[i] = f.settleRound(workers[i], 1, jobIDs[i], "partial", true)
	}

	// 2. Subscribe to all_workers_idle; force 6th publication while 7th is parked.
	wait1 := f.callWaitAllWorkersIdle("wait-r1")
	if wait1.Status != "parked" || wait1.LeaseID == "" {
		t.Fatalf("wait1 = %+v, want parked while w7 is parked", wait1)
	}
	f.rt.CoordinatorLoop().Cycles.OnWorkerCycleTerminal(ctx, f.sess.ID, jobIDs[5])
	if active, ok, err := f.awaitDB.ForSession(ctx, f.sess.ID); err != nil || !ok || active.ID != wait1.LeaseID {
		t.Fatalf("lease must stay armed while w7 is parked: ok=%v active=%+v err=%v", ok, active, err)
	}
	if rec, armed := f.rt.CoordinatorLoop().Waits.ActiveSleepRecord(f.sess.ID); armed && rec.Kind == loopwake.SleepHoldIdleAfterHost {
		t.Fatalf("must not install idle-after-host user sleep while w7 is parked: %+v", rec)
	}

	// 3. Resume and deliver w7 -> exactly 1 whole-set wake wins.
	resultIDs[6] = f.settleRound(workers[6], 1, jobIDs[6], "partial", true)
	f.rt.CoordinatorLoop().Cycles.OnWorkerCycleTerminal(ctx, f.sess.ID, jobIDs[6])
	wake1 := f.awaitSingleWake(2 * time.Second)
	if wake1.LeaseID == "" || wake1.Condition.Kind != "all_workers_idle" {
		t.Fatalf("expected all_workers_idle wake delivery, got %+v", wake1)
	}
	select {
	case dup := <-f.resumeCh:
		t.Fatalf("unexpected duplicate whole-set wake: %+v", dup)
	default:
	}

	// 4. Acknowledge all 7 results and close row 1 (4 rows remain pending).
	for i := range 7 {
		f.accountResult(resultIDs[i], fmt.Sprintf("acct-r1-%d", i+1))
	}
	progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{
		ID: seeded.Rows[0].ID, State: progresstest.State("done"),
	})

	// 5. Substantive progress prose with bad citation must block report promotion and user sleep.
	hostHistory := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Verify all five items."},
		{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostLoopWake, Visibility: api.MessageVisibilityInternal, Content: surface.HostLoopWakeSentinel},
	}
	dispBlocked := f.guards.CheckReportEligibility(ctx, f.sess, hostHistory, "implement_investigate", []string{"update_progress"})
	if dispBlocked == nil || dispBlocked.Status != promptresult.EligibilityStatusBlocked || dispBlocked.PendingProgressCount != 4 {
		t.Fatalf("expected blocked eligibility with 4 pending rows, got %+v", dispBlocked)
	}
	if reject, blocked := f.guards.BeforeFinish(
		ctx, f.sess, hostHistory,
		"Item 1 done [cite: bad#1]; items 2-5 still open.",
		guidance.CloseoutDraft{}, "implement_investigate", true, []string{"update_progress"}, true,
	); !blocked || reject == nil || reject.Code() != "PROGRESS_OPEN_BEFORE_CLOSEOUT" {
		t.Fatalf("bad-citation progress prose must block with PROGRESS_OPEN_BEFORE_CLOSEOUT: blocked=%v reject=%v", blocked, reject)
	}
	f.settlement.Begin(f.sess.ID)
	f.settlement.NoteEligibility(f.sess.ID, dispBlocked)
	testutil.FailErr(t, "finish blocked turn", f.settlement.Finish(ctx, f.sess.ID, false, true, ""))
	if rec, armed := f.rt.CoordinatorLoop().Waits.ActiveSleepRecord(f.sess.ID); armed && rec.Kind == loopwake.SleepHoldIdleAfterHost {
		t.Fatalf("blocked turn must not install awaiting-user idle sleep: %+v", rec)
	}

	// 6. Tool continuity (DC05): reusable partial workers keep instruct_worker + worker_history.
	aff, err := f.opsReader.SessionAffordances(ctx, f.actor, workerops.AffordanceScope{
		ActiveIntentSince:  intentStart,
		ActiveIntentJobIDs: jobIDs,
	})
	testutil.FailErr(t, "SessionAffordances", err)
	if !slices.Contains(aff.ToolNames(), "instruct_worker") || !slices.Contains(aff.ToolNames(), "worker_history") {
		t.Fatalf("expected instruct_worker and worker_history affordances, got %v", aff.ToolNames())
	}

	// 7. Dispatch 5 disjoint follow-ups (ordinal 2) on w2..w6; cover row 2 directly.
	r2Jobs := make([]string, 5)
	r2Results := make([]string, 5)
	for i := range 5 {
		w := workers[i+1]
		r2Jobs[i] = fmt.Sprintf("job-a-r2-%d", i+1)
		ord := f.admitRound(w, r2Jobs[i], "op-r2-"+r2Jobs[i], api.WorkerStatusRunning)
		if ord != 2 {
			t.Fatalf("worker %s follow-up ordinal = %d, want 2", w.Name, ord)
		}
	}
	progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{
		ID: seeded.Rows[1].ID, State: progresstest.State("done"),
	})

	// Hold w6 ordinal 2 on a second watch while w2..w5 settle.
	for i := range 4 {
		r2Results[i] = f.settleRound(workers[i+1], 2, r2Jobs[i], "complete", true)
	}
	wait2 := f.callWaitAllWorkersIdle("wait-r2")
	if wait2.Status != "parked" {
		t.Fatalf("wait2 = %+v, want parked while w6 ordinal 2 runs", wait2)
	}
	// Finish the turn that called wait() so waitThisTurn is consumed before the wake turn.
	f.settlement.Begin(f.sess.ID)
	testutil.FailErr(t, "finish wait2 turn", f.settlement.Finish(ctx, f.sess.ID, false, true, ""))
	r2Results[4] = f.settleRound(workers[5], 2, r2Jobs[4], "complete", true)
	f.rt.CoordinatorLoop().Cycles.OnWorkerCycleTerminal(ctx, f.sess.ID, r2Jobs[4])
	_ = f.awaitSingleWake(2 * time.Second)

	// 8. Acknowledge 5 follow-ups, close remaining rows 3..5, repair 1 citation, publish once.
	for i := range 5 {
		f.accountResult(r2Results[i], fmt.Sprintf("acct-r2-%d", i+1))
	}
	for i := 2; i < 5; i++ {
		progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{
			ID: seeded.Rows[i].ID, State: progresstest.State("done"),
		})
	}
	dispReady := f.guards.CheckReportEligibility(ctx, f.sess, hostHistory, "implement_investigate", []string{"update_progress"})
	if dispReady == nil || dispReady.Status != promptresult.EligibilityStatusEligible {
		t.Fatalf("expected eligible disposition after all obligations settled, got %+v", dispReady)
	}
	if reject, blocked := f.guards.BeforeFinish(
		ctx, f.sess, hostHistory,
		"All five items verified cleanly.",
		guidance.ParseCloseoutDraft("All five items verified cleanly.", citationmd.Options{}),
		"implement_investigate", true, []string{"update_progress"}, true,
	); blocked || reject != nil {
		t.Fatalf("repaired final report must pass BeforeFinish: blocked=%v reject=%v", blocked, reject)
	}
	testutil.FailErr(t, "promote final completion report", f.promoteCompletionDraft("final-report-a", "All five items verified cleanly.", dispReady))
	if got := f.countPublishedReports(); got != 1 {
		t.Fatalf("published completion report count = %d, want 1", got)
	}
	f.settlement.Begin(f.sess.ID)
	f.settlement.NoteEligibility(f.sess.ID, dispReady)
	testutil.FailErr(t, "finish settled turn", f.settlement.Finish(ctx, f.sess.ID, false, true, ""))
	rec, armed := f.rt.CoordinatorLoop().Waits.ActiveSleepRecord(f.sess.ID)
	if !armed || rec.Kind != loopwake.SleepHoldIdleAfterHost {
		t.Fatalf("settled eligible turn must arm idle-after-host sleep, got armed=%v rec=%+v", armed, rec)
	}
	testutil.FailErr(t, "settle pending", f.settlement.SettlePending(ctx, f.sess.ID))
}

func TestContinuityReplay_CaseA_ForcedLegacyFalseWakeVariant(t *testing.T) {
	ctx := t.Context()
	f := newReplayFixture(t, "case-a-legacy")
	intentStart := f.clock.Now().UTC().Add(-time.Second)

	seeded := progresstest.SeedRows(t, f.progressStore, f.sess.ID,
		progress.RowSpec{Label: "Item 1"},
		progress.RowSpec{Label: "Item 2"},
	)
	w1 := f.createWorker("rev-1", "child-leg-1")
	w2 := f.createWorker("rev-2", "child-leg-2")
	f.admitRound(w1, "job-leg-1", "admit-leg-1", api.WorkerStatusRunning)
	f.admitRound(w2, "job-leg-2", "admit-leg-2", api.WorkerStatusWaiting) // Parked.
	res1 := f.settleRound(w1, 1, "job-leg-1", "partial", true)
	f.accountResult(res1, "acct-leg-1")
	progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{
		ID: seeded.Rows[0].ID, State: progresstest.State("done"),
	})

	// Bypass the wait matcher in fixture setup: inject a legacy false-wake turn while w2 is parked.
	falseWakeHistory := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Check both items."},
		{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostLoopWake, Visibility: api.MessageVisibilityInternal, Content: surface.HostLoopWakeSentinel},
	}
	disp := f.guards.CheckReportEligibility(ctx, f.sess, falseWakeHistory, "implement_investigate", []string{"update_progress"})
	if disp == nil || disp.Status != promptresult.EligibilityStatusBlocked || !disp.HasActiveWorkers {
		t.Fatalf("forced legacy false wake must still block report eligibility, got %+v", disp)
	}
	if reject, blocked := f.guards.BeforeFinish(
		ctx, f.sess, falseWakeHistory, "Everything is done.", guidance.CloseoutDraft{},
		"implement_investigate", true, []string{"update_progress"}, true,
	); !blocked || reject == nil {
		t.Fatalf("report gate must hold independently of wait matcher: blocked=%v reject=%v", blocked, reject)
	}
	// Tool continuity must still expose instruct_worker + worker_history for reusable partial w1.
	aff, err := f.opsReader.SessionAffordances(ctx, f.actor, workerops.AffordanceScope{
		ActiveIntentSince:  intentStart,
		ActiveIntentJobIDs: []string{"job-leg-1", "job-leg-2"},
	})
	testutil.FailErr(t, "SessionAffordances", err)
	if !slices.Contains(aff.ToolNames(), "instruct_worker") {
		t.Fatalf("expected instruct_worker restored after legacy false wake, got %v", aff.ToolNames())
	}

	// Late result from w2 arrives and is accounted; row 2 closes -> promotion now succeeds.
	res2 := f.settleRound(w2, 1, "job-leg-2", "complete", true)
	f.accountResult(res2, "acct-leg-2")
	progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{
		ID: seeded.Rows[1].ID, State: progresstest.State("done"),
	})
	dispReady := f.guards.CheckReportEligibility(ctx, f.sess, falseWakeHistory, "implement_investigate", nil)
	if dispReady == nil || dispReady.Status != promptresult.EligibilityStatusEligible {
		t.Fatalf("expected eligible after late result recovery, got %+v", dispReady)
	}
	testutil.FailErr(t, "promote final report", f.promoteCompletionDraft("final-leg", "Both items complete.", dispReady))
	if got := f.countPublishedReports(); got != 1 {
		t.Fatalf("published reports = %d, want 1", got)
	}
}

func TestContinuityReplay_CaseA_DirectIdleAssignment(t *testing.T) {
	ctx := t.Context()
	f := newReplayFixture(t, "case-a-direct")
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Explain the layout."},
	}
	disp := f.guards.CheckReportEligibility(ctx, f.sess, history, "implement_investigate", nil)
	if disp == nil || disp.Status != promptresult.EligibilityStatusEligible {
		t.Fatalf("direct idle assignment must be immediately eligible, got %+v", disp)
	}
	testutil.FailErr(t, "promote direct report", f.promoteCompletionDraft("direct-1", "Layout explained.", disp))
	if got := f.countPublishedReports(); got != 1 {
		t.Fatalf("published reports = %d, want 1", got)
	}
	f.settlement.Begin(f.sess.ID)
	f.settlement.NoteEligibility(f.sess.ID, disp)
	testutil.FailErr(t, "finish direct turn", f.settlement.Finish(ctx, f.sess.ID, false, false, ""))
	testutil.FailErr(t, "settle direct turn", f.settlement.SettlePending(ctx, f.sess.ID))
}

func TestContinuityReplay_ColdRestartCompactionAndGenuineHold(t *testing.T) {
	ctx := t.Context()
	f := newReplayFixture(t, "restart-hold")
	seeded := progresstest.SeedRows(t, f.progressStore, f.sess.ID,
		progress.RowSpec{Label: "Step A"},
		progress.RowSpec{Label: "Step B"},
	)
	w1 := f.createWorker("rev-r", "child-r-1")
	f.admitRound(w1, "job-r-1", "admit-r-1", api.WorkerStatusWaiting) // Parked.

	// Cold restart: rebuild all in-memory services over the same SQLite database.
	f.mountHostServices()

	// Compaction checkpoint in history must not erase pending rows or parked worker.
	compactedHistory := []api.Message{
		{ID: "c1", Role: api.MessageRoleAssistant, Content: "Compacted summary.", CompactionCheckpoint: true},
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Continue work."},
		{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostLoopWake, Visibility: api.MessageVisibilityInternal, Content: surface.HostLoopWakeSentinel},
	}
	disp := f.guards.CheckReportEligibility(ctx, f.sess, compactedHistory, "implement_investigate", nil)
	if disp == nil || disp.Status != promptresult.EligibilityStatusBlocked || !disp.HasActiveWorkers || disp.PendingProgressCount != 2 {
		t.Fatalf("cold restart + compaction must preserve parked worker and 2 pending rows, got %+v", disp)
	}

	// Genuine human ask_user hold must park with SleepHoldPendingAsk, not idle-after-host.
	f.pendingUserAsk = true
	f.settlement.Begin(f.sess.ID)
	testutil.FailErr(t, "finish turn with pending ask", f.settlement.Finish(ctx, f.sess.ID, false, true, ""))
	rec, armed := f.rt.CoordinatorLoop().Waits.ActiveSleepRecord(f.sess.ID)
	if !armed || rec.Kind != loopwake.SleepHoldPendingAsk {
		t.Fatalf("pending ask must arm SleepHoldPendingAsk, got armed=%v rec=%+v", armed, rec)
	}
	f.pendingUserAsk = false

	// Close out remaining work after restart to confirm clean recovery.
	res := f.settleRound(w1, 1, "job-r-1", "complete", true)
	f.accountResult(res, "acct-r-1")
	for _, row := range seeded.Rows {
		progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{
			ID: row.ID, State: progresstest.State("done"),
		})
	}
	dispAfter := f.guards.CheckReportEligibility(ctx, f.sess, compactedHistory, "implement_investigate", nil)
	if dispAfter == nil || dispAfter.Status != promptresult.EligibilityStatusEligible {
		t.Fatalf("expected eligible after post-restart completion, got %+v", dispAfter)
	}
}

func TestContinuityReplay_NonReviewDocumentComparisonTransfer(t *testing.T) {
	ctx := t.Context()
	f := newReplayFixture(t, "doc-compare")
	seeded := progresstest.SeedRows(t, f.progressStore, f.sess.ID,
		progress.RowSpec{Label: "Summarize document A"},
		progress.RowSpec{Label: "Summarize document B"},
		progress.RowSpec{Label: "Synthesize comparison"},
	)
	docA := f.createWorker("doc-a", "child-doc-a")
	docB := f.createWorker("doc-b", "child-doc-b")
	docC := f.createWorker("doc-c", "child-doc-c")
	f.admitRound(docA, "job-doc-a", "admit-doc-a", api.WorkerStatusRunning)
	f.admitRound(docB, "job-doc-b", "admit-doc-b", api.WorkerStatusRunning)
	f.admitRound(docC, "job-doc-c", "admit-doc-c", api.WorkerStatusWaiting) // Delayed lookup.

	resA := f.settleRound(docA, 1, "job-doc-a", "complete", true)
	resB := f.settleRound(docB, 1, "job-doc-b", "complete", true)
	waitRes := f.callWaitAllWorkersIdle("wait-docs")
	if waitRes.Status != "parked" {
		t.Fatalf("document comparison wait = %+v, want parked while doc-c lookup is pending", waitRes)
	}
	f.settlement.Begin(f.sess.ID)
	testutil.FailErr(t, "finish wait-docs turn", f.settlement.Finish(ctx, f.sess.ID, false, true, ""))

	resC := f.settleRound(docC, 1, "job-doc-c", "complete", true)
	f.rt.CoordinatorLoop().Cycles.OnWorkerCycleTerminal(ctx, f.sess.ID, "job-doc-c")
	_ = f.awaitSingleWake(2 * time.Second)

	f.accountResult(resA, "acct-doc-a")
	f.accountResult(resB, "acct-doc-b")
	f.accountResult(resC, "acct-doc-c")
	for _, row := range seeded.Rows {
		progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{
			ID: row.ID, State: progresstest.State("done"),
		})
	}

	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Compare documents A, B, and C."},
		{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostLoopWake, Visibility: api.MessageVisibilityInternal, Content: surface.HostLoopWakeSentinel},
	}
	disp := f.guards.CheckReportEligibility(ctx, f.sess, history, "implement_investigate", nil)
	if disp == nil || disp.Status != promptresult.EligibilityStatusEligible {
		t.Fatalf("expected eligible document comparison report, got %+v", disp)
	}
	testutil.FailErr(t, "promote comparison report", f.promoteCompletionDraft("doc-report-1", "Comparison complete.", disp))
	if got := f.countPublishedReports(); got != 1 {
		t.Fatalf("published reports = %d, want 1", got)
	}
	f.settlement.Begin(f.sess.ID)
	f.settlement.NoteEligibility(f.sess.ID, disp)
	testutil.FailErr(t, "finish comparison turn", f.settlement.Finish(ctx, f.sess.ID, false, true, ""))
	rec, armed := f.rt.CoordinatorLoop().Waits.ActiveSleepRecord(f.sess.ID)
	if !armed || rec.Kind != loopwake.SleepHoldIdleAfterHost {
		t.Fatalf("settled comparison turn must arm idle-after-host sleep, got armed=%v rec=%+v", armed, rec)
	}
}
