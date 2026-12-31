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

func (replayGate) InProgress(context.Context, string) (bool, error) { return false, nil }

type replayProfiles struct{}

func (replayProfiles) PromptToolProfile(context.Context, *api.Session) (string, error) {
	return "full", nil
}

type replayFeedback struct{}

func (replayFeedback) RenderResult(_ context.Context, _ string, res *oar.PipelineResult) (*guidance.Refusal, bool, error) {
	if res == nil || res.Decision == nil || res.Decision.Effect != oarcore.EffectBlock {
		return nil, false, nil
	}
	return guidance.NewRefusal(res.Decision.Code, res.Decision.Code.String()), true, nil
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
	f.opsReader = workerops.NewReader(f.records, svcs.Tasks, nil, f.queue.Branches, nil)
	f.progressStore = progress.NewSQLStore(f.sqlDB, f.sessionStore)
	f.workerState = workeroutcomes.NewState(workeroutcomes.StatePorts{
		Workers:         svcs.Tasks,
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
		WorkerKnown:    func(context.Context, string, string) (bool, error) { return true, nil },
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
		_, err = f.sqlDB.ExecContext(f.t.Context(), `UPDATE worker_jobs SET status = ?1, hold_reason = iif(?1 = 'held', 'decision', '') WHERE id = ?2`, string(status), id)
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
		CompletionReport: &api.WorkerCompletionReport{LegStatus: api.CompletionLegStatus(legStatus), Brief: "synthetic " + legStatus},
	})
	testutil.FailErr(f.t, "marshal worker result", err)
	resStr := string(raw)
	_, err = f.sqlDB.ExecContext(f.t.Context(),
		`UPDATE worker_jobs SET status = ?, hold_reason = '', result_json = ?, completed_at = ? WHERE id = ?`,
		string(api.WorkerStatusComplete), resStr, now, jobID)
	testutil.FailErr(f.t, "update worker_jobs terminal "+jobID, err)
	_, err = f.sqlDB.ExecContext(f.t.Context(),
		`INSERT INTO worker_results(id, worker_job_id, status, result_json, error, created_at) VALUES(?, ?, ?, ?, '', ?)`,
		resultID, jobID, string(api.WorkerStatusComplete), resStr, now)
	testutil.FailErr(f.t, "insert worker_results "+jobID, err)
	_, err = f.sqlDB.ExecContext(f.t.Context(),
		`UPDATE worker_rounds SET settled_at = ?, checkpoint_id = '' WHERE worker_id = ? AND ordinal = ?`,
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

// parkedSetCase is one generated worker set: n workers on one round, the one at
// parkedAt parked on a running read, the others settled with the leg statuses
// the outcome mix assigns.
type parkedSetCase struct {
	n, parkedAt int
	mix         string
}

func (c parkedSetCase) legStatus(i int) string {
	switch c.mix {
	case "complete":
		return "complete"
	case "partial":
		return "partial"
	default:
		if i%2 == 0 {
			return "complete"
		}
		return "partial"
	}
}

func parkedSetCases() []parkedSetCase {
	var out []parkedSetCase
	for _, n := range []int{1, 2, 4, 7} {
		for _, parkedAt := range []int{0, n - 1} {
			for _, mix := range []string{"complete", "partial", "mixed"} {
				if n == 1 && mix != "partial" {
					continue
				}
				out = append(out, parkedSetCase{n: n, parkedAt: parkedAt, mix: mix})
			}
			if n == 1 {
				break
			}
		}
	}
	return out
}

// While any worker in a set is parked, every consumer counts the set
// outstanding: the parent reading, the in-flight counts and the cycle idle
// check, the whole-set wait, report eligibility and the finish guards, and
// settlement never installs an idle sleep. Once the parked worker settles, one
// whole-set wake wins, open plan rows still block the report, and the settled
// set reports and sleeps idle exactly once.
func TestParkedWorkerKeepsEveryConsumerOutstanding(t *testing.T) {
	for _, c := range parkedSetCases() {
		t.Run(fmt.Sprintf("%d_workers_parked_at_%d_%s", c.n, c.parkedAt, c.mix), func(t *testing.T) {
			ctx := t.Context()
			f := newReplayFixture(t, fmt.Sprintf("parked-%d-%d-%s", c.n, c.parkedAt, c.mix))
			intentStart := f.clock.Now().UTC().Add(-time.Second)
			seeded := progresstest.SeedRows(t, f.progressStore, f.sess.ID,
				progress.RowSpec{Label: "Item 1"},
				progress.RowSpec{Label: "Item 2"},
			)
			workers := make([]workerrecords.Worker, c.n)
			jobIDs := make([]string, c.n)
			resultIDs := make([]string, c.n)
			anyPartial := false
			lastSettled := -1
			for i := range c.n {
				workers[i] = f.createWorker(fmt.Sprintf("worker-%d", i+1), fmt.Sprintf("child-%d", i+1))
				jobIDs[i] = fmt.Sprintf("job-r1-%d", i+1)
				status := api.WorkerStatusRunning
				if i == c.parkedAt {
					status = api.WorkerStatusWaiting
				}
				f.admitRound(workers[i], jobIDs[i], "admit-"+jobIDs[i], status)
			}
			for i := range c.n {
				if i == c.parkedAt {
					continue
				}
				leg := c.legStatus(i)
				anyPartial = anyPartial || leg == "partial"
				resultIDs[i] = f.settleRound(workers[i], 1, jobIDs[i], leg, true)
				lastSettled = i
			}

			reading, err := f.workerState.ReadParent(ctx, f.sess)
			testutil.FailErr(t, "read parent", err)
			if reading.Capacity().OccupiedSlots != 0 || reading.WholeSetWait("").Satisfied {
				t.Fatalf("parked worker: occupied slots %d, whole set satisfied %v", reading.Capacity().OccupiedSlots, reading.WholeSetWait("").Satisfied)
			}
			counts := f.workerState.CountsForSession(ctx, f.sess)
			full := f.workerState.ForSession(ctx, f.sess)
			idle, err := f.workerState.WorkerCycleIdle(ctx, f.sess, "")
			testutil.FailErr(t, "worker cycle idle", err)
			if counts.WorkersInFlight != 1 || full.WorkersInFlight != 1 || idle {
				t.Fatalf("in flight %d/%d, cycle idle %v; want the parked worker in flight", counts.WorkersInFlight, full.WorkersInFlight, idle)
			}

			history := []api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Check both items."},
				{Role: api.MessageRoleUser, Origin: api.MessageOriginHost, Kind: api.MessageKindHostLoopWake, Visibility: api.MessageVisibilityInternal, Content: surface.HostLoopWakeSentinel},
			}
			disp := f.guards.CheckReportEligibility(ctx, f.sess, history, "implement_investigate", []string{"update_progress"})
			if disp == nil || disp.Status != promptresult.EligibilityStatusBlocked || !disp.HasActiveWorkers {
				t.Fatalf("parked worker must block report eligibility as an active worker, got %+v", disp)
			}
			if reject, blocked := f.guards.BeforeFinish(ctx, f.sess, history, "Everything is done.", guidance.CloseoutDraft{},
				"implement_investigate", true, []string{"update_progress"}, true); !blocked || reject == nil {
				t.Fatalf("finish must hold while a worker is parked: blocked=%v reject=%v", blocked, reject)
			}
			if anyPartial {
				aff, err := f.opsReader.SessionAffordances(ctx, f.actor, workerops.AffordanceScope{ActiveIntentSince: intentStart, ActiveIntentJobIDs: jobIDs})
				testutil.FailErr(t, "session affordances", err)
				if !slices.Contains(aff.ToolNames(), "instruct_worker") || !slices.Contains(aff.ToolNames(), "worker_history") {
					t.Fatalf("reusable partial workers must keep instruct_worker and worker_history, got %v", aff.ToolNames())
				}
			}

			wait := f.callWaitAllWorkersIdle("wait-r1")
			if wait.Status != "parked" || wait.LeaseID == "" {
				t.Fatalf("wait = %+v, want parked while a worker is parked", wait)
			}
			if lastSettled >= 0 {
				f.rt.CoordinatorLoop().Cycles.OnWorkerCycleTerminal(ctx, f.sess.ID, jobIDs[lastSettled])
			}
			if active, ok, err := f.awaitDB.ForSession(ctx, f.sess.ID); err != nil || !ok || active.ID != wait.LeaseID {
				t.Fatalf("lease must stay armed while a worker is parked: ok=%v active=%+v err=%v", ok, active, err)
			}
			if rec, armed := f.rt.CoordinatorLoop().Waits.ActiveSleepRecord(f.sess.ID); armed && rec.Kind == loopwake.SleepHoldIdleAfterHost {
				t.Fatalf("idle sleep installed while a worker is parked: %+v", rec)
			}

			// The parked worker settles: exactly one whole-set wake wins.
			resultIDs[c.parkedAt] = f.settleRound(workers[c.parkedAt], 1, jobIDs[c.parkedAt], "partial", true)
			f.rt.CoordinatorLoop().Cycles.OnWorkerCycleTerminal(ctx, f.sess.ID, jobIDs[c.parkedAt])
			if wake := f.awaitSingleWake(2 * time.Second); wake.LeaseID != wait.LeaseID || wake.Condition.Kind != "all_workers_idle" {
				t.Fatalf("whole-set wake = %+v, want the armed lease", wake)
			}
			select {
			case dup := <-f.resumeCh:
				t.Fatalf("duplicate whole-set wake: %+v", dup)
			default:
			}

			for i := range c.n {
				f.accountResult(resultIDs[i], fmt.Sprintf("acct-%d", i+1))
			}
			progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{ID: seeded.Rows[0].ID, State: progresstest.State("done")})
			dispOpen := f.guards.CheckReportEligibility(ctx, f.sess, history, "implement_investigate", []string{"update_progress"})
			if dispOpen == nil || dispOpen.Status != promptresult.EligibilityStatusBlocked || dispOpen.PendingProgressCount != 1 || !dispOpen.HasOpenPartialOutcome {
				t.Fatalf("an open row must block the report after the set settles partial, got %+v", dispOpen)
			}
			f.settlement.Begin(f.sess.ID)
			f.settlement.NoteEligibility(f.sess.ID, dispOpen)
			testutil.FailErr(t, "finish blocked turn", f.settlement.Finish(ctx, f.sess.ID, false, true, ""))
			if rec, armed := f.rt.CoordinatorLoop().Waits.ActiveSleepRecord(f.sess.ID); armed && rec.Kind == loopwake.SleepHoldIdleAfterHost {
				t.Fatalf("blocked turn installed an idle sleep: %+v", rec)
			}

			progresstest.UpdateRows(t, f.progressStore, f.sess.ID, progress.UpdateRowSpec{ID: seeded.Rows[1].ID, State: progresstest.State("done")})
			dispReady := f.guards.CheckReportEligibility(ctx, f.sess, history, "implement_investigate", []string{"update_progress"})
			if dispReady == nil || dispReady.Status != promptresult.EligibilityStatusEligible {
				t.Fatalf("settled set with a closed plan must be eligible, got %+v", dispReady)
			}
			testutil.FailErr(t, "promote final report", f.promoteCompletionDraft("final-report", "Both items verified.", dispReady))
			if got := f.countPublishedReports(); got != 1 {
				t.Fatalf("published reports = %d, want 1", got)
			}
			f.settlement.Begin(f.sess.ID)
			f.settlement.NoteEligibility(f.sess.ID, dispReady)
			testutil.FailErr(t, "finish settled turn", f.settlement.Finish(ctx, f.sess.ID, false, true, ""))
			if rec, armed := f.rt.CoordinatorLoop().Waits.ActiveSleepRecord(f.sess.ID); !armed || rec.Kind != loopwake.SleepHoldIdleAfterHost {
				t.Fatalf("settled eligible turn must sleep idle, got armed=%v rec=%+v", armed, rec)
			}
			testutil.FailErr(t, "settle pending", f.settlement.SettlePending(ctx, f.sess.ID))
		})
	}
}

func TestDirectAssignmentWithoutWorkersReportsAndSettlesOnce(t *testing.T) {
	ctx := t.Context()
	f := newReplayFixture(t, "direct-assignment")
	hub := events.NewMemoryHub()
	status := execution.NewStatus(f.sessionStore.Sessions, f.sessionStore.Transcript)
	status.SetPublisher(&events.Publisher{Hub: hub})
	f.settlement = turnsettlement.New(f.sessionStore.Sessions, replayGate{}, &promptstate.MutexRegistry{}, status, nil, &batchcontrol.Service{})
	f.settlement.SetRuntime(f.rt)
	f.settlement.SetProgress(f.progressStore)

	eventsCh, unsubscribe, err := hub.Subscribe(ctx, events.Subscription{Project: f.projectID, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe hub", err)
	defer unsubscribe()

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
	if !f.settlement.Pending(f.sess.ID) {
		t.Fatal("expected direct eligible turn to register pending settlement before SettlePending")
	}
	testutil.FailErr(t, "settle direct turn", f.settlement.SettlePending(ctx, f.sess.ID))
	testutil.FailErr(t, "repeat settle direct turn", f.settlement.SettlePending(ctx, f.sess.ID))

	gotSess, err := f.sessionStore.Sessions.Get(ctx, f.sess.ID)
	testutil.FailErr(t, "get settled session", err)
	if gotSess.Status != api.SessionStatusIdle {
		t.Fatalf("session status = %q, want idle", gotSess.Status)
	}
	if f.settlement.Pending(f.sess.ID) {
		t.Fatal("pending settlement was not cleared after SettlePending")
	}
	if got := f.countPublishedReports(); got != 1 {
		t.Fatalf("published reports after repeat settle = %d, want 1", got)
	}
	var idleDispositions []api.SessionIdleDisposition
	for {
		select {
		case env := <-eventsCh:
			raw, marshalErr := json.Marshal(env.Data)
			testutil.FailErr(t, "marshal event data", marshalErr)
			var ev api.SessionEvent
			if json.Unmarshal(raw, &ev) == nil && ev.IdleDisposition != "" {
				idleDispositions = append(idleDispositions, ev.IdleDisposition)
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	if len(idleDispositions) != 1 || idleDispositions[0] != api.SessionIdleDispositionCompleted {
		t.Fatalf("idle dispositions = %v, want [completed]", idleDispositions)
	}

	// Contrast: a live open progress obligation must prevent idle settlement.
	progresstest.SeedRows(t, f.progressStore, f.sess.ID, progress.RowSpec{Label: "Still open"})
	blockedDisp := f.guards.CheckReportEligibility(ctx, f.sess, history, "implement_investigate", nil)
	if blockedDisp == nil || blockedDisp.Status != promptresult.EligibilityStatusBlocked {
		t.Fatalf("open progress row must block direct eligibility, got %+v", blockedDisp)
	}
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
