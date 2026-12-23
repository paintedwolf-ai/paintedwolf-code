package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/boards"
	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/server"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWatchProducersAuthorityAndStateLookup(t *testing.T) {
	wireWatchProducers(nil, nil)
	wireProcessOutputWatchProducer(nil, nil)
	bindWorkerOutcomeWatches(nil, nil)

	database := testdbfixture.Open(t, "watch_producers.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)

	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	testdbseed.InsertChildSession(t, database, "child-prod-1", parent.ID)

	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-p1', ?, ?, 'child-prod-1', 'implementer', 'complete', 'work', 'work', '2026-05-01T10:00:00Z')`,
		testdbseed.DefaultProjectID, parent.ID)
	testutil.FailErr(t, "insert worker job", err)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock)
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession:           repos.Sessions.Get,
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				WorkerCycleIdle:      func(context.Context, *api.Session, string) (bool, error) { return true, nil },
			}
		},
	})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = bg.Lifecycle.Close(context.Background()) })
	procs := processcontrol.New(database, repos.Sessions, nil, nil, nil)
	procs.Background = bg

	b := newTestWatchProducerBuilder(t, database, repos, procs, rt)
	wireWatchProducers(b, ws)
	wireProcessOutputWatchProducer(b, ws)

	if ok, code := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerPerson}}); !ok || code != "" {
		t.Fatalf("person authority = (%v, %q), want (true, \"\")", ok, code)
	}
	if ok, code := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: "missing"}}); ok || code != "SESSION_UNAVAILABLE" {
		t.Fatalf("missing session authority = (%v, %q), want (false, SESSION_UNAVAILABLE)", ok, code)
	}
	if ok, code := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: parent.ID, ProjectID: "other-proj"}}); ok || code != "PROJECT_MISMATCH" {
		t.Fatalf("project mismatch authority = (%v, %q), want (false, PROJECT_MISMATCH)", ok, code)
	}
	if ok, code := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID}}); !ok || code != "" {
		t.Fatalf("valid session authority = (%v, %q), want (true, \"\")", ok, code)
	}

	snap, err := lookupCoordinatorWatchState(b, t.Context(), parent.ID)
	testutil.FailErr(t, "lookup coordinator watch state", err)
	if !snap.HasWorkerCycle || len(snap.SettledWorkers) != 1 || snap.SettledWorkers[0].Status != "complete" {
		t.Fatalf("coordinator watch state = %+v", snap)
	}
	gotParent, _, gotJob := resolveChildWorkerIdentity(b, t.Context(), "child-prod-1")
	if gotParent != parent.ID || gotJob != "job-p1" {
		t.Fatalf("resolveChildWorkerIdentity = (%q, %q), want (%q, job-p1)", gotParent, gotJob, parent.ID)
	}
}

func newTestWatchProducerBuilder(
	t *testing.T,
	database *db.Store,
	repos *sessionstore.Repositories,
	procs *processcontrol.Service,
	rt *coordinator.Runtime,
) *serveBuilder {
	t.Helper()
	res := newRuntimeResources()
	t.Cleanup(func() { _ = (&ServeApp{resources: res}).Close() })
	return &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), resources: res},
		storage: persistence.Runtime{Database: database, Sessions: repos},
		sessions: &sessions.Runtime{
			Decisions: sessiondecisions.NewSQL(database),
			Manager: &session.Host{
				Processes: procs,
				Coordinator: &coordinatorcontrol.Service{
					Workers: &coordinatorcontrol.Workers{},
					Scans:   &coordinatorcontrol.Scans{},
				},
			},
		},
		workerRuntime: &workerruntime.Runtime{Cancel: &worker.CancelService{}},
		server:        server.Runtime{Coordinator: rt},
	}
}

func TestWatchProducersHooksAndOutcomeBridge(t *testing.T) {
	database := testdbfixture.Open(t, "watch_bridge.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)

	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	testdbseed.InsertChildSession(t, database, "child-bridge-1", parent.ID)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 11, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock)
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	res := newRuntimeResources()
	b := &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), resources: res},
		storage: persistence.Runtime{Database: database, Sessions: repos},
		sessions: &sessions.Runtime{
			Manager: &session.Host{
				Coordinator: &coordinatorcontrol.Service{
					Workers: &coordinatorcontrol.Workers{},
					Scans:   &coordinatorcontrol.Scans{},
				},
			},
		},
		workerRuntime: &workerruntime.Runtime{Cancel: &worker.CancelService{}},
		server:        server.Runtime{Coordinator: rt},
	}
	wireWatchProducers(b, ws)

	mgr := b.sessions.Manager
	mgr.Coordinator.Workers.OnWatchTerminal(t.Context(), parent.ID, "job-1")
	mgr.Coordinator.Workers.OnWatchRunning(t.Context(), parent.ID, "job-1", "fixer", "notice", "notice", "occ-1", "working")
	_ = mgr.Coordinator.Scans.OnWatchScanFinished(t.Context(), parent.ID, api.CodeScan{
		ID:            "scan-1",
		Status:        api.CodeScanStatusComplete,
		Categories:    []api.ScanCategory{"security", "quality"},
		FindingsCount: 1,
	})
	testutil.FailErr(t, "settle canceled job-1", b.workerRuntime.Cancel.OnJobSettled(t.Context(), "child-bridge-1", "job-1"))

	bridge := &worker.SessionOutcomeBridge{}
	bindWorkerOutcomeWatches(b, bridge)
	testutil.FailErr(t, "settle job-1", bridge.OnJobSettled(t.Context(), "child-bridge-1", "job-1"))
	probe := watchIngressProbe{
		store: ws, owner: watch.Owner{ProjectID: testdbseed.DefaultProjectID, SessionID: parent.ID},
		matched: map[string]bool{},
	}
	failure := probe.register(t, awaitstore.Condition{Kind: "worker_failed", Handles: []string{"job-failed"}}, watch.Authority{})
	for _, st := range []string{"complete", "failed", "needs_decision"} {
		_ = bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-"+st, st, "done")
	}

	_ = bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-failed", "failed", "done")
	probe.expectMatch(t, failure, "worker_failed")

	repochange.Notify(t.Context(), repochange.Event{Kind: repochange.WorktreeChanged, ProjectDir: rootDir})
	testutil.FailErr(t, "close resources", (&ServeApp{resources: res}).Close())
}

// A settled round's subscription belongs to the first unsettled round its
// settlement led to, through rounds stopped before they ran, and to nobody when
// there is none.
func TestSettledRoundSubscriptionsFollowTheAssignment(t *testing.T) {
	type round struct {
		status  string
		hasNext bool
	}
	for name, tc := range map[string]struct {
		rounds []round
		want   string
	}{
		"next round queued":                  {[]round{{"complete", true}, {"pending", false}}, "job-2"},
		"stopped round led to an instructed": {[]round{{"canceled", true}, {"pending", false}}, "job-2"},
		"next round stopped, then another":   {[]round{{"complete", true}, {"canceled", true}, {"pending", false}}, "job-3"},
		"next round stopped for good":        {[]round{{"complete", true}, {"canceled", false}}, ""},
		"no next round":                      {[]round{{"complete", false}}, ""},
		"failed":                             {[]round{{"failed", false}}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			database := testdbfixture.Open(t, "watch_round_transfer.db")
			testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
			repos := sessionstore.NewSQL(database)
			parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create parent session", err)
			childID := "child-transfer-1"
			testdbseed.InsertChildSession(t, database, childID, parent.ID)
			_, err = database.ExecContext(t.Context(), `INSERT INTO workers
				(id, session_id, project_id, name, agent_type, scope_mode, charter_json, child_session_id, next_round_ordinal, next_message_seq, operation_id, created_at, updated_at)
				VALUES ('w-1', ?, ?, 'fixer', 'implementer', 'write', '{"goal":"work"}', ?, ?, 1, 'op-w1', '2026-12-21T12:00:00Z', '2026-12-21T12:00:00Z')`,
				parent.ID, testdbseed.DefaultProjectID, childID, len(tc.rounds)+1)
			testutil.FailErr(t, "insert worker", err)
			for i, r := range tc.rounds {
				ordinal := i + 1
				jobID := fmt.Sprintf("job-%d", ordinal)
				_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs
					(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
					VALUES (?, ?, ?, ?, 'implementer', ?, 'work', 'work', '2026-12-21T12:00:00Z')`,
					jobID, testdbseed.DefaultProjectID, parent.ID, childID, r.status)
				testutil.FailErr(t, "insert "+jobID, err)
				var settledAt, nextRound any
				if r.status != "pending" {
					settledAt = "2026-12-21T12:01:00Z"
				}
				if r.hasNext {
					nextRound = ordinal + 1
				}
				_, err = database.ExecContext(t.Context(), `INSERT INTO worker_rounds
					(worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, started_by, next_round)
					VALUES ('w-1', ?, ?, 'local', 'op-' || ?, '2026-12-21T12:00:00Z', ?, 'dispatch', ?)`,
					ordinal, jobID, jobID, settledAt, nextRound)
				testutil.FailErr(t, "insert round for "+jobID, err)
			}

			ws := watch.NewStore(database, testutil.NewFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)))
			rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
			rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)
			delivery := &workermessaging.Delivery{}
			b := &serveBuilder{
				startup:       startupBootstrap{ctx: t.Context(), resources: newRuntimeResources()},
				storage:       persistence.Runtime{Database: database, Sessions: repos},
				boards:        &boards.Runtime{WorkerMessages: delivery},
				workerRuntime: &workerruntime.Runtime{Cancel: &worker.CancelService{}},
				server:        server.Runtime{Coordinator: rt},
			}
			wireWatchProducers(b, ws)
			bridge := &worker.SessionOutcomeBridge{}
			bindWorkerOutcomeWatches(b, bridge)
			sub, err := ws.Register(t.Context(), watch.RegisterRequest{
				Owner:      watch.Owner{Kind: watch.OwnerJob, ProjectID: testdbseed.DefaultProjectID, SessionID: childID, WorkerJobID: "job-1"},
				Delivery:   watch.DeliveryCollect,
				Repeat:     true,
				Conditions: []awaitstore.Condition{{Kind: "file_change", Path: "src"}},
			})
			testutil.FailErr(t, "register worker subscription", err)

			// A stop settles the job itself before its outcome is delivered.
			testutil.FailErr(t, "settle by stop", b.workerRuntime.Cancel.OnJobSettled(t.Context(), childID, "job-1"))
			testutil.FailErr(t, "settle by delivery", bridge.OnJobSettled(t.Context(), childID, "job-1"))
			for i := range tc.rounds {
				jobID := fmt.Sprintf("job-%d", i+1)
				got, err := delivery.CarriedSubscriptions(t.Context(), childID, jobID)
				testutil.FailErr(t, "subscriptions of "+jobID, err)
				if held := slices.Equal(got, []string{sub.Handle}); held != (jobID == tc.want) || (!held && len(got) != 0) {
					t.Fatalf("%s holds %v, want the subscription on %q", jobID, got, tc.want)
				}
			}
		})
	}
}

type stubAppWatchResultProjection struct {
	tasks map[string]workeroutcomes.SummaryInput
}

func (s stubAppWatchResultProjection) TaskByID(jobID string) (workeroutcomes.SummaryInput, bool) {
	task, ok := s.tasks[jobID]
	return task, ok
}

func (s stubAppWatchResultProjection) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, r api.WorkerResult) (string, error) {
	return r.Status, nil
}

func (s stubAppWatchResultProjection) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}

func (s stubAppWatchResultProjection) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}

func (s stubAppWatchResultProjection) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

func TestBindWorkerOutcomeWatchesFaultInjectionRetiresNothingAndRetries(t *testing.T) {
	database := testdbfixture.Open(t, "watch_round_faults.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)

	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	childID := "child-fault-1"
	testdbseed.InsertChildSession(t, database, childID, parent.ID)

	for _, job := range []struct {
		id     string
		status string
	}{
		{"job-fault-1", "complete"},
		{"job-fault-2", "pending"},
	} {
		_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, ?, ?, 'implementer', ?, 'work', 'work', '2026-12-21T12:00:00Z')`,
			job.id, testdbseed.DefaultProjectID, parent.ID, childID, job.status)
		testutil.FailErr(t, "insert "+job.id, err)
	}
	_, err = database.ExecContext(t.Context(), `INSERT INTO workers
		(id, session_id, project_id, name, agent_type, scope_mode, charter_json, child_session_id, next_round_ordinal, next_message_seq, operation_id, created_at, updated_at)
		VALUES ('w-fault', ?, ?, 'fixer', 'implementer', 'write', '{"goal":"work"}', ?, 3, 1, 'op-wf', '2026-12-21T12:00:00Z', '2026-12-21T12:00:00Z')`,
		parent.ID, testdbseed.DefaultProjectID, childID)
	testutil.FailErr(t, "insert worker", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_rounds
		(worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, started_by, next_round)
		VALUES ('w-fault', 1, 'job-fault-1', 'local', 'op-rf1', '2026-12-21T12:00:00Z', '2026-12-21T12:01:00Z', 'dispatch', 2),
		       ('w-fault', 2, 'job-fault-2', 'local', 'op-rf2', '2026-12-21T12:01:00Z', NULL, 'continuation', NULL)`)
	testutil.FailErr(t, "insert worker rounds", err)

	clock := testutil.NewFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock)
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	b := &serveBuilder{
		startup:       startupBootstrap{ctx: t.Context(), resources: newRuntimeResources()},
		storage:       persistence.Runtime{Database: database, Sessions: repos},
		workerRuntime: &workerruntime.Runtime{Cancel: &worker.CancelService{}},
		server:        server.Runtime{Coordinator: rt},
	}
	wireWatchProducers(b, ws)
	bridge := &worker.SessionOutcomeBridge{
		Results: stubAppWatchResultProjection{
			tasks: map[string]workeroutcomes.SummaryInput{
				"job-fault-1": {JobID: "job-fault-1", ParentSessionID: parent.ID, ChildSessionID: childID},
				"job-fault-2": {JobID: "job-fault-2", ParentSessionID: parent.ID, ChildSessionID: childID},
			},
		},
	}
	bindWorkerOutcomeWatches(b, bridge)

	r1Owner := watch.Owner{Kind: watch.OwnerJob, ProjectID: testdbseed.DefaultProjectID, SessionID: childID, WorkerJobID: "job-fault-1"}
	r2Owner := watch.Owner{Kind: watch.OwnerJob, ProjectID: testdbseed.DefaultProjectID, SessionID: childID, WorkerJobID: "job-fault-2"}
	sub, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      r1Owner,
		Delivery:   watch.DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Path: "src"}},
	})
	testutil.FailErr(t, "register subscription", err)

	// Fault 1: a read error must fail delivery and retire nothing.
	_, err = database.ExecContext(t.Context(), `ALTER TABLE worker_rounds RENAME TO worker_rounds_bak`)
	testutil.FailErr(t, "inject read fault", err)
	err = bridge.OnWorkerComplete(t.Context(), "job-fault-1", api.WorkerResult{Status: string(api.WorkerSummaryStatusPartial)})
	_, restoreErr := database.ExecContext(t.Context(), `ALTER TABLE worker_rounds_bak RENAME TO worker_rounds`)
	testutil.FailErr(t, "restore worker_rounds", restoreErr)
	if err == nil {
		t.Fatal("expected OnWorkerComplete to fail when the following round cannot be read")
	}
	liveR1, err := ws.LiveSubscriptionHandles(t.Context(), r1Owner)
	testutil.FailErr(t, "live handles after read fault", err)
	if len(liveR1) != 1 || liveR1[0] != sub.Handle {
		t.Fatalf("expected subscription %s still live on job-fault-1 after read fault, got %+v", sub.Handle, liveR1)
	}

	// Fault 2: TransferJobWatches write error must fail delivery and retire nothing.
	_, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_watch_transfer
		BEFORE UPDATE ON watch_registrations
		BEGIN SELECT RAISE(ABORT, 'injected transfer write fault'); END`)
	testutil.FailErr(t, "inject transfer fault", err)
	err = bridge.OnWorkerComplete(t.Context(), "job-fault-1", api.WorkerResult{Status: string(api.WorkerSummaryStatusPartial)})
	_, dropErr := database.ExecContext(t.Context(), `DROP TRIGGER fail_watch_transfer`)
	testutil.FailErr(t, "drop transfer fault", dropErr)
	if err == nil {
		t.Fatal("expected OnWorkerComplete to fail when TransferJobWatches write fails")
	}
	liveR1, err = ws.LiveSubscriptionHandles(t.Context(), r1Owner)
	testutil.FailErr(t, "live handles after transfer fault", err)
	if len(liveR1) != 1 || liveR1[0] != sub.Handle {
		t.Fatalf("expected subscription %s still live on job-fault-1 after transfer fault, got %+v", sub.Handle, liveR1)
	}

	// Retry completes the transfer to job-fault-2.
	testutil.FailErr(t, "retry OnWorkerComplete for job-fault-1", bridge.OnWorkerComplete(t.Context(), "job-fault-1", api.WorkerResult{Status: string(api.WorkerSummaryStatusPartial)}))
	liveR2, err := ws.LiveSubscriptionHandles(t.Context(), r2Owner)
	testutil.FailErr(t, "live handles on job-fault-2 after retry", err)
	if len(liveR2) != 1 || liveR2[0] != sub.Handle {
		t.Fatalf("expected subscription %s transferred to job-fault-2 on retry, got %+v", sub.Handle, liveR2)
	}

	// Fault 3: RetireOwner write error when no next round follows must fail delivery and retry.
	_, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_watch_retire
		BEFORE UPDATE ON watch_registrations
		BEGIN SELECT RAISE(ABORT, 'injected retire write fault'); END`)
	testutil.FailErr(t, "inject retire fault", err)
	err = bridge.OnWorkerComplete(t.Context(), "job-fault-2", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)})
	_, dropErr = database.ExecContext(t.Context(), `DROP TRIGGER fail_watch_retire`)
	testutil.FailErr(t, "drop retire fault", dropErr)
	if err == nil {
		t.Fatal("expected OnWorkerComplete to fail when RetireOwner write fails")
	}
	liveR2, err = ws.LiveSubscriptionHandles(t.Context(), r2Owner)
	testutil.FailErr(t, "live handles after retire fault", err)
	if len(liveR2) != 1 || liveR2[0] != sub.Handle {
		t.Fatalf("expected subscription %s still live on job-fault-2 before retry, got %+v", sub.Handle, liveR2)
	}

	// Retry completes retirement.
	testutil.FailErr(t, "retry OnWorkerComplete for job-fault-2", bridge.OnWorkerComplete(t.Context(), "job-fault-2", api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}))
	liveR2, err = ws.LiveSubscriptionHandles(t.Context(), r2Owner)
	testutil.FailErr(t, "live handles after final retire retry", err)
	if len(liveR2) != 0 {
		t.Fatalf("expected 0 live handles on job-fault-2 after retire retry, got %+v", liveR2)
	}
}

func TestBuildRoundOpeningNamesCarriedSubscriptions(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")

	root := t.TempDir()
	built, err := Build(t.Context(), testBuildConfig(t, configlayout.FindModuleRoot()))
	testutil.FailErr(t, "Build", err)
	t.Cleanup(func() { testutil.FailErr(t, "close built app", built.Close()) })

	testdbseed.InsertProjectRoot(t, built.DB, testdbseed.DefaultProjectID, root)
	parent, err := built.Sessions.Manager.Chats.CreateForProject(t.Context(), testdbseed.DefaultProjectID, api.SessionPostureBuild)
	testutil.FailErr(t, "create parent session", err)

	sqlDB, ok := built.DB.(*db.Store)
	if !ok {
		t.Fatalf("expected *db.Store, got %T", built.DB)
	}
	childID := "child-opening-1"
	testdbseed.InsertChildSession(t, sqlDB, childID, parent.ID)
	for _, job := range []struct {
		id     string
		status string
	}{
		{"job-open-1", "complete"},
		{"job-open-2", "running"},
	} {
		_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, ?, ?, 'implementer', ?, 'work', 'work', '2026-12-21T12:00:00Z')`,
			job.id, testdbseed.DefaultProjectID, parent.ID, childID, job.status)
		testutil.FailErr(t, "insert "+job.id, err)
	}
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO workers
		(id, session_id, project_id, name, agent_type, scope_mode, charter_json, child_session_id, next_round_ordinal, next_message_seq, operation_id, created_at, updated_at)
		VALUES ('w-open', ?, ?, 'fixer', 'implementer', 'write', '{"goal":"Finish the parser"}', ?, 3, 1, 'op-wo', '2026-12-21T12:00:00Z', '2026-12-21T12:00:00Z')`,
		parent.ID, testdbseed.DefaultProjectID, childID)
	testutil.FailErr(t, "insert worker", err)
	_, err = sqlDB.ExecContext(t.Context(), `INSERT INTO worker_rounds
		(worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, started_by, next_round)
		VALUES ('w-open', 1, 'job-open-1', 'local', 'op-ro1', '2026-12-21T12:00:00Z', '2026-12-21T12:01:00Z', 'dispatch', 2),
		       ('w-open', 2, 'job-open-2', 'local', 'op-ro2', '2026-12-21T12:01:00Z', NULL, 'continuation', NULL)`)
	testutil.FailErr(t, "insert worker rounds", err)

	ws := built.CoordinatorRuntime.CoordinatorLoop().Waits.Subscriptions.WatchStore()
	if ws == nil {
		t.Fatal("expected watch store wired by Build")
	}
	sub, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerJob, ProjectID: testdbseed.DefaultProjectID, SessionID: childID, WorkerJobID: "job-open-1"},
		Delivery:   watch.DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Path: "src"}},
	})
	testutil.FailErr(t, "register round 1 subscription", err)
	_, err = ws.TransferJobWatches(t.Context(), childID, "job-open-1", "job-open-2")
	testutil.FailErr(t, "transfer watch to round 2", err)

	childSess := &api.Session{ID: childID, ParentSessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID}
	msgDelivery := built.Sessions.Manager.Coordinator.Assembly.MessageDelivery
	if msgDelivery == nil {
		t.Fatal("expected MessageDelivery wired by Build")
	}
	frame, hasFrame, err := msgDelivery.RoundFrame(workercontext.WithJob(t.Context(), "job-open-2"), childSess)
	testutil.FailErr(t, "RoundFrame for round 2", err)
	if !hasFrame {
		t.Fatal("expected round 2 frame")
	}
	if len(frame.CarriedSubscriptions) != 1 || frame.CarriedSubscriptions[0] != sub.Handle {
		t.Fatalf("expected RoundFrame.CarriedSubscriptions [%s], got %+v", sub.Handle, frame.CarriedSubscriptions)
	}
	block := inject.RenderWorkerRoundBlock(t.Context(), built.Workers.InjectRenderer, childID, frame)
	if !strings.Contains(block.Header, sub.Handle) {
		t.Fatalf("expected round 2 opening to name live subscription %s, got %q", sub.Handle, block.Header)
	}
	if !strings.Contains(block.Header, "Background processes from the previous round have ended.") {
		t.Fatalf("expected round 2 opening to state previous round processes ended, got %q", block.Header)
	}
}
