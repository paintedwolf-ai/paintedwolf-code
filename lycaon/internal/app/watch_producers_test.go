package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/internal/workspace"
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
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession:           repos.Sessions.Get,
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{Known: true}, nil
				},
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

	if ok, code, err := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerPerson, ProjectID: testdbseed.DefaultProjectID, OwnerPersonID: testdbseed.OwnerID(t, database)}}); err != nil || !ok || code != "" {
		t.Fatalf("person authority = (%v, %q), want (true, \"\")", ok, code)
	}
	if ok, code, err := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: "missing"}}); err != nil || ok || code != watch.AuthorityReasonSessionUnavailable {
		t.Fatalf("missing session authority = (%v, %q), want (false, SESSION_UNAVAILABLE)", ok, code)
	}
	if ok, code, err := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: parent.ID, ProjectID: "other-proj"}}); err != nil || ok || code != watch.AuthorityReasonProjectMismatch {
		t.Fatalf("project mismatch authority = (%v, %q), want (false, PROJECT_MISMATCH)", ok, code)
	}
	if ok, code, err := checkWatchAuthority(b, t.Context(), watch.Registration{Owner: watch.Owner{Kind: watch.OwnerSession, SessionID: parent.ID, ProjectID: testdbseed.DefaultProjectID}}); err != nil || !ok || code != "" {
		t.Fatalf("valid session authority = (%v, %q), want (true, \"\")", ok, code)
	}

	b.sessions.Manager.Workspace = scope.New(repos.Sessions)
	checkSource := func(reg watch.Registration, wantCode watch.AuthorityReason) {
		t.Helper()
		ok, code, err := checkWatchAuthority(b, t.Context(), reg)
		if err != nil || ok != (wantCode == "") || code != wantCode {
			t.Fatalf("%s authority = (%v,%q,%v), want code %q", reg.Owner.Kind, ok, code, err, wantCode)
		}
	}
	auth, err := watch.ProjectAuthority(t.Context(), database, parent.ProjectID)
	testutil.FailErr(t, "current roots", err)
	root := auth.Roots[0]
	reg := watch.Registration{
		Owner:     watch.Owner{Kind: watch.OwnerSession, SessionID: parent.ID, ProjectID: parent.ProjectID},
		Authority: auth, Conditions: []awaitstore.Condition{{Kind: "file_change", Root: root.RootID, Path: "README.md"}},
	}
	checkSource(reg, "")
	reg.Authority.Roots[0].BranchID = "old-branch"
	checkSource(reg, watch.AuthorityReasonSourceUnavailable)
	reg.Authority.Roots[0] = root
	reg.Owner.SessionID = "child-prod-1"
	checkSource(reg, watch.AuthorityReasonJobMismatch)
	services := worker.NewSQLServices(database, 1)
	b.workerRuntime.Queue, b.workerRuntime.Tasks = services.Queue, services.Tasks
	reg.Owner.Kind = watch.OwnerJob
	reg.Owner.WorkerJobID = "job-p1"
	checkSource(reg, watch.AuthorityReasonJobUnavailable)
	_, err = database.ExecContext(t.Context(), "UPDATE worker_jobs SET status='running' WHERE id='job-p1'")
	testutil.FailErr(t, "activate job", err)
	checkSource(reg, "")
	branchRel := filepath.Join(enginepaths.WorkerBranchesDirName, "job-p1")
	branch := filepath.Join(db.DataDir(database), branchRel)
	testutil.FailErr(t, "create branch", os.MkdirAll(branch, 0700))
	_, err = database.ExecContext(t.Context(), "UPDATE worker_jobs SET workspace_relpath=? WHERE id='job-p1'", branchRel)
	testutil.FailErr(t, "assign branch", err)
	setLayout := func(id, path string) {
		t.Helper()
		testutil.FailErr(t, "worker roots", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
			SnapshotComplete: true,
			Roots:            []workspace.JobMetaRoot{{ID: id, Label: "worker", Path: path, IsPrimary: true}},
		}))
	}
	setLayout(root.RootID, root.Path)
	checkSource(reg, watch.AuthorityReasonSourceUnavailable)
	reg.Authority, err = auth.WorkerBranch(branch)
	testutil.FailErr(t, "capture worker root", err)
	if len(reg.Authority.Roots) != 1 || reg.Authority.Roots[0].Path != branch {
		t.Fatalf("watch must probe the worker tree: %+v", reg.Authority)
	}
	checkSource(reg, "")
	otherPath := t.TempDir()
	otherID := testdbseed.InsertProjectRoot(t, database, parent.ProjectID, otherPath)
	setLayout(otherID, otherPath)
	checkSource(reg, watch.AuthorityReasonSourceUnavailable)
	reg.Authority = auth
	_, err = database.ExecContext(t.Context(), "UPDATE worker_jobs SET status='complete' WHERE id='job-p1'")
	testutil.FailErr(t, "complete job", err)
	checkSource(reg, watch.AuthorityReasonJobUnavailable)
	reg.Owner = watch.Owner{Kind: watch.OwnerPerson, ProjectID: parent.ProjectID, OwnerPersonID: "removed"}
	checkSource(reg, watch.AuthorityReasonOwnerAccessRevoked)
	reg.Owner.OwnerPersonID = testdbseed.OwnerID(t, database)
	checkSource(reg, "")
	_, err = database.ExecContext(t.Context(), "UPDATE project_roots SET path=? WHERE id=?", t.TempDir(), root.RootID)
	testutil.FailErr(t, "move project root", err)
	checkSource(reg, watch.AuthorityReasonSourceUnavailable)
	reg.Owner = watch.Owner{Kind: watch.OwnerSession, SessionID: parent.ID, ProjectID: parent.ProjectID}
	checkSource(reg, watch.AuthorityReasonSourceUnavailable)

	snap, err := lookupCoordinatorWatchState(b, t.Context(), parent.ID)
	testutil.FailErr(t, "lookup coordinator watch state", err)
	if !snap.HasWorkerCycle || len(snap.SettledWorkers) != 1 || snap.SettledWorkers[0].Status != api.WorkerStatusComplete {
		t.Fatalf("coordinator watch state = %+v", snap)
	}
	assertWorkerWatchSettlement(t, b, ws, parent.ID)
	gotParent, _, gotJob := resolveChildWorkerIdentity(b, t.Context(), "child-prod-1")
	if gotParent != parent.ID || gotJob != "job-p1" {
		t.Fatalf("resolveChildWorkerIdentity = (%q, %q), want (%q, job-p1)", gotParent, gotJob, parent.ID)
	}
}

// Registration before or after terminal delivery observes the same watch outcome.
func assertWorkerWatchSettlement(t *testing.T, b *serveBuilder, ws *watch.Store, sessionID string) {
	t.Helper()
	bridge := &worker.SessionOutcomeBridge{}
	bindWorkerOutcomeWatches(b, bridge)
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: sessionID}
	for _, status := range api.AllWorkerStatusValues() {
		job := "watch-" + string(status)
		_, err := b.storage.Database.ExecContext(t.Context(), `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, ?, 'implementer', ?, 'work', 'work', '2026-05-01T10:00:00Z')`,
			job, owner.ProjectID, sessionID, api.WorkerStatusRunning)
		testutil.FailErr(t, "create running job", err)
		condition := awaitstore.Condition{Kind: "next_worker_done", Handles: []string{job}}
		register := func(phase string) watch.RegisterReceipt {
			r, err := ws.Register(t.Context(), watch.RegisterRequest{
				Owner: owner, InvocationID: phase + "-" + string(status), Conditions: []awaitstore.Condition{condition},
			})
			testutil.FailErr(t, "register worker watch", err)
			return r
		}
		live := register("live")
		_, err = b.storage.Database.ExecContext(t.Context(), "UPDATE worker_jobs SET status = ?1, hold_reason = iif(?1 = 'held', 'decision', '') WHERE id = ?2", status, job)
		testutil.FailErr(t, "set job status", err)
		replay := register("replay")
		if !status.IsTerminal() {
			if replay.PendingMatches != 0 {
				t.Fatalf("nonterminal job %s matched on registration", status)
			}
			continue
		}
		if !bridge.OnWorkerWatchTerminal(t.Context(), sessionID, job, string(status), "done") {
			t.Fatalf("terminal delivery for %s did not match", status)
		}
		before, err := ws.Inspect(t.Context(), owner, live.Handle)
		testutil.FailErr(t, "inspect live watch", err)
		after, err := ws.Inspect(t.Context(), owner, replay.Handle)
		testutil.FailErr(t, "inspect replayed watch", err)
		if replay.PendingMatches != 1 || before.LatestMatch == nil || after.LatestMatch == nil ||
			before.LatestMatch.Outcome != after.LatestMatch.Outcome || before.LatestMatch.OccurrenceID != after.LatestMatch.OccurrenceID {
			t.Fatalf("%s live and reconstructed matches differ: %+v, %+v", status, before.LatestMatch, after.LatestMatch)
		}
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
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: repos.Sessions.Get,
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{Known: true}, nil
				},
			}
		},
	})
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
		store: ws, owner: watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: parent.ID},
		matched: map[string]bool{},
	}
	failure := probe.register(t, awaitstore.Condition{Kind: "worker_failed", Handles: []string{"job-failed"}}, watch.Authority{})
	held := probe.register(t, awaitstore.Condition{Kind: "next_worker_done", Handles: []string{"job-held"}}, watch.Authority{})
	unknown, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:        probe.owner,
		InvocationID: "ingress-next_worker_done-unknown",
		Conditions:   []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"job-unknown"}}},
	})
	testutil.FailErr(t, "register unknown status watch", err)
	for _, st := range []string{"complete", "failed", "needs_decision", "held"} {
		_ = bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-"+st, st, "done")
	}
	if bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-unknown", "future_unknown", "done") {
		t.Fatal("unknown summary status must be rejected")
	}

	_ = bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-failed", "failed", "done")
	probe.expectMatch(t, failure, "worker_failed")
	probe.expectMatch(t, held, "next_worker_done")
	if insp, err := ws.Inspect(t.Context(), probe.owner, unknown.Handle); err != nil || insp.LatestMatch != nil {
		t.Fatalf("unknown summary status unexpectedly matched: insp=%+v err=%v", insp, err)
	}

	repochange.Notify(t.Context(), repochange.Event{Kind: repochange.WorktreeChanged, ProjectDir: rootDir})
	testutil.FailErr(t, "close resources", (&ServeApp{resources: res}).Close())
}

func TestLookupCoordinatorWatchStatePropagatesReadErrorAndInterrupts(t *testing.T) {
	database := testdbfixture.Open(t, "watch_state_reading.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)

	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)

	var reading workeroutcomes.ParentReading
	var readErr error
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession: repos.Sessions.Get,
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return reading, readErr
				},
			}
		},
	})
	procs := processcontrol.New(database, repos.Sessions, nil, nil, nil)
	b := newTestWatchProducerBuilder(t, database, repos, procs, rt)

	// 1. Read error propagates instead of fabricating idle.
	readErr = errors.New("db unavailable")
	if _, err := lookupCoordinatorWatchState(b, t.Context(), parent.ID); err == nil {
		t.Fatal("expected error from lookupCoordinatorWatchState on read failure")
	}

	readErr = &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownRecoveryRequired, SessionID: parent.ID}
	recovering, err := lookupCoordinatorWatchState(b, t.Context(), parent.ID)
	testutil.FailErr(t, "lookup during recovery", err)
	if recovering.AllWorkersIdle || recovering.WholeSetInterruptReason != workeroutcomes.WaitInterruptUnknown || recovering.HasParentGeneration {
		t.Fatalf("recovery produced a certified worker set: %+v", recovering)
	}

	// Asking worker surfaces decision_pending interrupt reason and handles.
	readErr = nil
	reading = workeroutcomes.ParentReading{
		ProjectID: testdbseed.DefaultProjectID, CoordinatorSessionID: parent.ID, Known: true, Generation: 3,
		Workers: []workeroutcomes.WorkerReading{
			{
				Key:             workeroutcomes.WorkerRoundKey{WorkerID: "w-1", WorkerName: "rev-ask", JobID: "job-ask"},
				State:           workerstate.Asking,
				DecisionPending: true,
			},
		},
	}
	snap, err := lookupCoordinatorWatchState(b, t.Context(), parent.ID)
	testutil.FailErr(t, "lookup asking snapshot", err)
	if snap.AllWorkersIdle || snap.WholeSetInterruptReason != workeroutcomes.WaitInterruptDecision {
		t.Fatalf("snap = %+v, want AllWorkersIdle=false and decision_pending", snap)
	}
	if len(snap.WholeSetInterruptHandles) != 1 || snap.WholeSetInterruptHandles[0] != "rev-ask" {
		t.Fatalf("handles = %v, want [rev-ask]", snap.WholeSetInterruptHandles)
	}
	if !snap.HasParentGeneration || snap.ParentGeneration != 3 {
		t.Fatalf("generation = (%v, %d), want (true, 3)", snap.HasParentGeneration, snap.ParentGeneration)
	}
}

// A settled worker round classifies the same way live and on replay, for every
// job status: replay reports every terminal job and no other, with the outcome
// a live event for that status reports.
func TestWorkerWatchesClassifyEveryStatusAlikeLiveAndOnReplay(t *testing.T) {
	database := testdbfixture.Open(t, "watch_status_parity.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	repos := sessionstore.NewSQL(database)
	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession:           repos.Sessions.Get,
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits:               func(context.Context, *api.Session) settings.SessionLimits { return settings.DefaultSessionLimits() },
				ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
					return workeroutcomes.ParentReading{Known: true}, nil
				},
			}
		},
	})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)
	b := newTestWatchProducerBuilder(t, database, repos, processcontrol.New(database, repos.Sessions, nil, nil, nil), rt)
	wireWatchProducers(b, ws)
	bridge := &worker.SessionOutcomeBridge{}
	bindWorkerOutcomeWatches(b, bridge)

	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: parent.ProjectID, SessionID: parent.ID}
	register := func(job string) watch.RegisterReceipt {
		t.Helper()
		receipt, err := ws.Register(t.Context(), watch.RegisterRequest{
			Owner: owner, InvocationID: "watch-" + job,
			Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{job}}},
		})
		testutil.FailErr(t, "register worker watch", err)
		return receipt
	}
	outcome := func(receipt watch.RegisterReceipt) string {
		t.Helper()
		view, err := ws.Inspect(t.Context(), owner, receipt.Handle)
		testutil.FailErr(t, "inspect worker watch", err)
		if view.LatestMatch == nil {
			return ""
		}
		return view.LatestMatch.Outcome
	}
	for _, status := range api.AllWorkerStatusValues() {
		job := "replay-" + string(status)
		_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, agent_type, status, hold_reason, prompt, brief, created_at)
			VALUES (?1, ?2, ?3, 'implementer', ?4, iif(?4 = 'held', 'decision', ''), 'work', 'work', '2026-05-01T12:00:00Z')`,
			job, testdbseed.DefaultProjectID, parent.ID, string(status))
		testutil.FailErr(t, "insert worker job", err)
		replayed := outcome(register(job))
		if !status.IsTerminal() {
			if replayed != "" {
				t.Errorf("%s: an unsettled job replayed as %q", status, replayed)
			}
			continue
		}
		live := "live-" + string(status)
		receipt := register(live)
		_ = bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, live, string(status), "done")
		if got := outcome(receipt); replayed == "" || got != replayed {
			t.Errorf("%s: replay outcome %q, live outcome %q", status, replayed, got)
		}
	}
}

func TestWatchProducersRetriesFailedRetireOwner(t *testing.T) {
	database := testdbfixture.Open(t, "watch_retire_retry.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	repos := sessionstore.NewSQL(database)
	ctx := t.Context()

	parent, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	testdbseed.InsertChildSession(t, database, "child-retire-1", parent.ID)
	_, err = database.ExecContext(ctx, `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-retire-1', ?, ?, 'child-retire-1', 'implementer', 'running', 'work', 'work', '2026-05-01T13:00:00Z')`,
		testdbseed.DefaultProjectID, parent.ID)
	testutil.FailErr(t, "insert worker job", err)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 13, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	res := newRuntimeResources()
	t.Cleanup(func() { _ = (&ServeApp{resources: res}).Close() })
	b := &serveBuilder{
		startup:       startupBootstrap{ctx: ctx, resources: res},
		storage:       persistence.Runtime{Database: database, Sessions: repos},
		workerRuntime: &workerruntime.Runtime{Cancel: &worker.CancelService{}},
	}
	wireWatchProducers(b, ws)

	owner := watch.JobOwner("child-retire-1", "job-retire-1")
	owner.ProjectID = testdbseed.DefaultProjectID
	rec, err := ws.Register(ctx, watch.RegisterRequest{
		Owner:      owner,
		Delivery:   watch.DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"cmd-retire"}}},
	})
	testutil.FailErr(t, "register worker watch", err)

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	b.workerRuntime.Cancel.OnJobRetired(canceledCtx, "child-retire-1", "job-retire-1")

	stillLive, err := ws.Inspect(ctx, owner, rec.Handle)
	testutil.FailErr(t, "inspect watch after failed retire", err)
	if stillLive.State != watch.StateLive {
		t.Fatalf("watch state after failed retire = %q, want %q", stillLive.State, watch.StateLive)
	}

	clock.Advance(2 * time.Second)
	testutil.FailErr(t, "AdvanceDue retry retire", ws.AdvanceDue(ctx))

	retired, err := ws.Inspect(ctx, owner, rec.Handle)
	testutil.FailErr(t, "inspect watch after retry", err)
	if retired.State != watch.StateTerminal {
		t.Fatalf("watch state after retry = %q, want %q", retired.State, watch.StateTerminal)
	}
}
