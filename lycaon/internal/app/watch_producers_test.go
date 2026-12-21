package app

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/app/persistence"
	"github.com/lycaon/lycaon/internal/app/server"
	"github.com/lycaon/lycaon/internal/app/sessions"
	"github.com/lycaon/lycaon/internal/app/workerruntime"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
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
	b.workerRuntime.Cancel.OnJobRetired(t.Context(), "child-bridge-1", "job-1")

	bridge := &worker.SessionOutcomeBridge{}
	bindWorkerOutcomeWatches(b, bridge)
	bridge.OnJobRetired(t.Context(), "child-bridge-1", "job-1")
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

func TestBindWorkerOutcomeWatchesTransfersSubscriptionsAcrossRounds(t *testing.T) {
	database := testdbfixture.Open(t, "watch_round_transfer.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)

	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	childID := "child-transfer-1"
	testdbseed.InsertChildSession(t, database, childID, parent.ID)

	for _, job := range []struct {
		id     string
		status string
	}{
		{"job-round-1", "complete"},
		{"job-round-2", "pending"},
	} {
		_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, ?, ?, 'implementer', ?, 'work', 'work', '2026-12-21T12:00:00Z')`,
			job.id, testdbseed.DefaultProjectID, parent.ID, childID, job.status)
		testutil.FailErr(t, "insert "+job.id, err)
	}
	_, err = database.ExecContext(t.Context(), `INSERT INTO workers
		(id, session_id, project_id, name, agent_type, scope_mode, charter_json, child_session_id, next_round_ordinal, next_message_seq, operation_id, created_at, updated_at)
		VALUES ('w-1', ?, ?, 'fixer', 'implementer', 'write', '{"goal":"work"}', ?, 3, 1, 'op-w1', '2026-12-21T12:00:00Z', '2026-12-21T12:00:00Z')`,
		parent.ID, testdbseed.DefaultProjectID, childID)
	testutil.FailErr(t, "insert worker", err)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_rounds
		(worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, started_by, next_round)
		VALUES ('w-1', 1, 'job-round-1', 'local', 'op-r1', '2026-12-21T12:00:00Z', '2026-12-21T12:01:00Z', 'dispatch', 2),
		       ('w-1', 2, 'job-round-2', 'local', 'op-r2', '2026-12-21T12:01:00Z', NULL, 'continuation', NULL)`)
	testutil.FailErr(t, "insert worker rounds", err)

	clock := testutil.NewFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock)
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	exec := &worker.LocalWorkerExecutor{}
	b := &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), resources: newRuntimeResources()},
		storage: persistence.Runtime{Database: database, Sessions: repos},
		workerRuntime: &workerruntime.Runtime{
			Cancel:   &worker.CancelService{},
			Executor: exec,
		},
		server: server.Runtime{Coordinator: rt},
	}
	wireWatchProducers(b, ws)
	bridge := &worker.SessionOutcomeBridge{}
	bindWorkerOutcomeWatches(b, bridge)

	sub, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerJob, ProjectID: testdbseed.DefaultProjectID, SessionID: childID, WorkerJobID: "job-round-1"},
		Delivery:   watch.DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Path: "src"}},
	})
	testutil.FailErr(t, "register worker subscription", err)

	nextID := bridge.NextRoundJobID(t.Context(), "job-round-1")
	if nextID != "job-round-2" {
		t.Fatalf("expected next round job-round-2, got %q", nextID)
	}
	bridge.OnJobContinued(t.Context(), childID, "job-round-1", nextID)

	carried := exec.CarriedSubscriptions(t.Context(), childID, "job-round-2")
	if len(carried) != 1 || carried[0] != sub.Handle {
		t.Fatalf("expected Executor.CarriedSubscriptions [%s], got %+v", sub.Handle, carried)
	}

	if none := bridge.NextRoundJobID(t.Context(), "job-round-2"); none != "" {
		t.Fatalf("expected no next round for job-round-2, got %q", none)
	}
	bridge.OnJobRetired(t.Context(), childID, "job-round-2")
	if after := exec.CarriedSubscriptions(t.Context(), childID, "job-round-2"); len(after) != 0 {
		t.Fatalf("expected no carried subscriptions after retirement, got %+v", after)
	}
}
