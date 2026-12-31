package app

import (
	"context"
	"errors"
	"net/http"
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
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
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
	// The task names the parent that owns the job, also when the child's chat has another one.
	owner, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create owning session", err)
	testdbseed.InsertChildSession(t, database, "child-prod-2", parent.ID)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-p2', ?, ?, 'child-prod-2', 'implementer', 'complete', 'work', 'work', '2026-05-01T10:00:00Z')`,
		testdbseed.DefaultProjectID, owner.ID)
	testutil.FailErr(t, "insert job of another parent", err)
	if gotParent, _, gotJob := resolveChildWorkerIdentity(b, t.Context(), "child-prod-2"); gotParent != owner.ID || gotJob != "job-p2" {
		t.Fatalf("resolveChildWorkerIdentity(child-prod-2) = (%q, %q), want (%q, job-p2)", gotParent, gotJob, owner.ID)
	}
	if missingParent, _, missingJob := resolveChildWorkerIdentity(b, t.Context(), "child-missing"); missingParent != "" || missingJob != "" {
		t.Fatalf("resolveChildWorkerIdentity(missing) = (%q, %q), want empty", missingParent, missingJob)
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
	res := newRuntimeResources(t.Context())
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

	res := newRuntimeResources(t.Context())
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
		ID:                "scan-1",
		Status:            api.CodeScanStatusComplete,
		Categories:        []api.ScanCategory{"security", "quality"},
		ScanFindingCounts: api.ScanFindingCounts{FindingsCount: 1},
	})
	// Verify job retirement independently withdraws child-session watches.
	childOwner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "child-bridge-1"}
	childReg, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner: childOwner, InvocationID: "retire-check",
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"job-1"}}},
	})
	testutil.FailErr(t, "register child watch before retirement", err)
	b.workerRuntime.Cancel.OnJobRetired(t.Context(), "child-bridge-1", "job-1")
	if insp, err := ws.Inspect(t.Context(), childOwner, childReg.Handle); err != nil {
		t.Fatalf("inspect child watch after retirement: %v", err)
	} else if insp.State == "active" {
		t.Fatalf("child watch remained active after job retirement: %+v", insp)
	}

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
	res := newRuntimeResources(t.Context())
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

type stubBridgeResults struct {
	db   *db.Store
	task workeroutcomes.SummaryInput
}

func (s stubBridgeResults) ReadTask(context.Context, string) (workeroutcomes.SummaryInput, bool, error) {
	return s.task, true, nil
}
func (s stubBridgeResults) ProjectResult(ctx context.Context, task workeroutcomes.SummaryInput, _ api.WorkerResult) (string, error) {
	if s.db != nil {
		if _, err := s.db.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete' WHERE id = ?`, task.JobID); err != nil {
			return "", err
		}
	}
	return string(api.WorkerSummaryStatusComplete), nil
}
func (s stubBridgeResults) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}
func (s stubBridgeResults) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}
func (s stubBridgeResults) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

type stubBridgeWorkers struct{ wakes int }

func (s *stubBridgeWorkers) Terminal(context.Context, string, string) {}
func (s *stubBridgeWorkers) AfterTerminal(context.Context, string, string, anchor.Envelope) {
	s.wakes++
}

type stubBridgeWakeState struct{}

func (stubBridgeWakeState) ShouldNudge(context.Context, string, string, string) bool { return true }

type stubBridgeClosure struct{}

func (stubBridgeClosure) Arm(context.Context, string, string) {}

func newOutcomeBridgeFixture(t *testing.T, dbName, jobID string) (*db.Store, *testutil.FakeClock, *watch.Store, *worker.SessionOutcomeBridge, *stubBridgeWorkers, watch.Owner, *int) {
	t.Helper()
	database := testdbfixture.Open(t, dbName)
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	repos := sessionstore.NewSQL(database)
	ctx := t.Context()

	parent, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	testdbseed.InsertChildSession(t, database, "child-"+jobID, parent.ID)
	_, err = database.ExecContext(ctx, `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'implementer', 'running', 'work', 'work', '2026-05-01T14:00:00Z')`,
		jobID, testdbseed.DefaultProjectID, parent.ID, "child-"+jobID)
	testutil.FailErr(t, "insert worker job", err)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 14, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	ambientWakes := 0
	ws.SetAmbientWakeGate(watch.AmbientWakeGate{
		SessionEligible: func(context.Context, string) (bool, bool) { return true, false },
		DispatchTurn: func(context.Context, string, string, string, *sessionstore.SubmissionAdmission) error {
			ambientWakes++
			return nil
		},
	})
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
	res := newRuntimeResources(t.Context())
	t.Cleanup(func() { _ = (&ServeApp{resources: res}).Close() })
	b := &serveBuilder{
		startup: startupBootstrap{ctx: ctx, resources: res},
		storage: persistence.Runtime{Database: database, Sessions: repos},
		server:  server.Runtime{Coordinator: rt},
	}
	wireWatchProducers(b, ws)
	workers := &stubBridgeWorkers{}
	bridge := &worker.SessionOutcomeBridge{
		Results: stubBridgeResults{db: database, task: workeroutcomes.SummaryInput{
			JobID: jobID, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: parent.ID, ChildSessionID: "child-" + jobID,
		}},
		Workers: workers,
		State:   stubBridgeWakeState{},
		Closure: stubBridgeClosure{},
	}
	bindWorkerOutcomeWatches(b, bridge)
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: parent.ID}
	return database, clock, ws, bridge, workers, owner, &ambientWakes
}

func TestOutcomeBridgeOneFailingOneGoodWatchWakesOnce(t *testing.T) {
	database, clock, ws, bridge, workers, owner, _ := newOutcomeBridgeFixture(t, "bridge_one_fail_one_good.db", "job-mix")
	ctx := t.Context()

	failing, err := ws.Register(ctx, watch.RegisterRequest{
		Owner: owner, Delivery: watch.DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"job-mix"}}},
	})
	testutil.FailErr(t, "register failing watch", err)
	good, err := ws.Register(ctx, watch.RegisterRequest{
		Owner: owner, Delivery: watch.DeliveryCollect,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"job-mix"}}},
	})
	testutil.FailErr(t, "register good watch", err)

	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_match_mix
		BEFORE INSERT ON watch_matches
		WHEN NEW.watch_id = '`+failing.WatchID+`'
		BEGIN
			SELECT RAISE(ABORT, 'injected failing watch match');
		END`)
	testutil.FailErr(t, "create trigger fail_match_mix", err)

	testutil.FailErr(t, "OnWorkerComplete", bridge.OnWorkerComplete(ctx, "job-mix", api.WorkerResult{Summary: "done"}))
	if workers.wakes != 0 {
		t.Fatalf("plain parent wakes = %d, want 0 when good watch claimed the worker end", workers.wakes)
	}
	goodView, err := ws.Inspect(ctx, owner, good.Handle)
	testutil.FailErr(t, "inspect good watch", err)
	if goodView.LatestMatch == nil {
		t.Fatal("good watch did not record match")
	}

	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_match_mix`)
	testutil.FailErr(t, "drop trigger fail_match_mix", err)
	clock.Advance(2 * time.Second)
	testutil.FailErr(t, "AdvanceDue replay failing watch", ws.AdvanceDue(ctx))
	failView, err := ws.Inspect(ctx, owner, failing.Handle)
	testutil.FailErr(t, "inspect failing watch after replay", err)
	if failView.LatestMatch == nil {
		t.Fatal("failing watch did not recover match on replay")
	}
	if workers.wakes != 0 {
		t.Fatalf("plain parent wakes after replay = %d, want 0", workers.wakes)
	}
}

func TestOutcomeBridgeOnlyFailingWatchWakesOnceTotal(t *testing.T) {
	database, clock, ws, bridge, workers, owner, _ := newOutcomeBridgeFixture(t, "bridge_only_fail.db", "job-only-fail")
	ctx := t.Context()

	failing, err := ws.Register(ctx, watch.RegisterRequest{
		Owner: owner, Delivery: watch.DeliveryWake,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"job-only-fail"}}},
	})
	testutil.FailErr(t, "register failing ambient watch", err)

	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_match_only
		BEFORE INSERT ON watch_matches
		WHEN NEW.watch_id = '`+failing.WatchID+`'
		BEGIN
			SELECT RAISE(ABORT, 'injected failing watch match');
		END`)
	testutil.FailErr(t, "create trigger fail_match_only", err)

	testutil.FailErr(t, "OnWorkerComplete", bridge.OnWorkerComplete(ctx, "job-only-fail", api.WorkerResult{Summary: "done"}))
	if workers.wakes != 0 {
		t.Fatalf("plain parent wakes = %d, want 0 when matching watch claimed the worker end", workers.wakes)
	}

	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_match_only`)
	testutil.FailErr(t, "drop trigger fail_match_only", err)
	clock.Advance(2 * time.Second)
	testutil.FailErr(t, "AdvanceDue after failing watch", ws.AdvanceDue(ctx))
	failView, err := ws.Inspect(ctx, owner, failing.Handle)
	testutil.FailErr(t, "inspect failing watch after replay", err)
	if failView.LatestMatch == nil {
		t.Fatal("failing watch was not satisfied on replay")
	}
	if workers.wakes != 0 {
		t.Fatalf("plain parent wakes = %d, want 0 (parent wakes through watch only)", workers.wakes)
	}
}

func TestOutcomeBridgeFailedRecordRecoversAfterRestartAndWakesOnce(t *testing.T) {
	database, clock, ws, bridge, workers, owner, _ := newOutcomeBridgeFixture(t, "bridge_restart.db", "job-restart")
	ctx := t.Context()

	failing, err := ws.Register(ctx, watch.RegisterRequest{
		Owner: owner, Delivery: watch.DeliveryWake,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"job-restart"}}},
	})
	testutil.FailErr(t, "register failing watch", err)

	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_match_restart
		BEFORE INSERT ON watch_matches
		WHEN NEW.watch_id = '`+failing.WatchID+`'
		BEGIN
			SELECT RAISE(ABORT, 'injected failing watch match before restart');
		END`)
	testutil.FailErr(t, "create trigger fail_match_restart", err)

	testutil.FailErr(t, "OnWorkerComplete", bridge.OnWorkerComplete(ctx, "job-restart", api.WorkerResult{Summary: "done"}))
	if workers.wakes != 0 {
		t.Fatalf("plain parent wakes = %d, want 0 when watch claimed before restart", workers.wakes)
	}

	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_match_restart`)
	testutil.FailErr(t, "drop trigger fail_match_restart", err)

	// Simulate host restart with a fresh watch.Store against the same database.
	restarted := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	restarted.SetCoordinatorStateLookup(func(lookupCtx context.Context, sessionID string) (watch.WorkerWatchStateSnapshot, error) {
		return lookupCoordinatorWatchState(&serveBuilder{storage: persistence.Runtime{Database: database}}, lookupCtx, sessionID)
	})
	wakeCh := make(chan struct{}, 4)
	restarted.SetAmbientWakeGate(watch.AmbientWakeGate{
		SessionEligible: func(context.Context, string) (bool, bool) { return true, false },
		DispatchTurn: func(context.Context, string, string, string, *sessionstore.SubmissionAdmission) error {
			wakeCh <- struct{}{}
			return nil
		},
	})
	wakeCtx, stopWakes := context.WithCancel(ctx)
	doneWakes := make(chan struct{})
	go func() {
		defer close(doneWakes)
		restarted.RunAmbientWakes(wakeCtx)
	}()
	defer func() {
		stopWakes()
		<-doneWakes
	}()

	testutil.FailErr(t, "Recover after restart", restarted.Recover(ctx))
	view, err := restarted.Inspect(ctx, owner, failing.Handle)
	testutil.FailErr(t, "inspect watch after restart recovery", err)
	if view.LatestMatch == nil {
		t.Fatal("watch was not satisfied after host restart recovery")
	}
	select {
	case <-wakeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for watch ambient wake after restart recovery")
	}
	if workers.wakes != 0 {
		t.Fatalf("plain parent wakes = %d, want 0", workers.wakes)
	}
}

func TestRuntimeResourcesClosesResourceImmediatelyWhenTrackFails(t *testing.T) {
	res := newRuntimeResources(t.Context())
	testutil.FailErr(t, "dispose device scope", res.lifecycle.Dispose(t.Context(), resourcelifecycle.DeviceScope()))

	closed := false
	res.Track("late-resource", 10, func(context.Context) error {
		closed = true
		return nil
	})
	if !closed {
		t.Fatal("failed Track did not close the unregistered resource immediately")
	}
	if res.Err() == nil {
		t.Fatal("res.Err() = nil after failed Track; want error")
	}
	res.setHTTPServer(&http.Server{})
	if res.httpServer != nil {
		t.Fatal("setHTTPServer stored a resource whose Track failed")
	}
}

func TestOutcomeBridgeTwoWorkersOneOnceOnlyWatchWakesOneWatchOnePlain(t *testing.T) {
	database, _, ws, bridge, workers, owner, _ := newOutcomeBridgeFixture(t, "bridge_two_workers_once_only.db", "job-race-1")
	ctx := t.Context()

	// Insert a second worker job for the same parent.
	testdbseed.InsertChildSession(t, database, "child-job-race-2", owner.SessionID)
	_, err := database.ExecContext(ctx, `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES ('job-race-2', ?, ?, 'child-job-race-2', 'implementer', 'running', 'work', 'work', '2026-05-01T14:00:00Z')`,
		testdbseed.DefaultProjectID, owner.SessionID)
	testutil.FailErr(t, "insert second worker job", err)

	// One once-only (Repeat: false) watch matching any worker of the parent.
	rec, err := ws.Register(ctx, watch.RegisterRequest{
		Owner: owner, Delivery: watch.DeliveryWake, Repeat: false,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done"}},
	})
	testutil.FailErr(t, "register once-only watch", err)

	// Simulate the race where liveSessionWatches saw the watch as live, then another worker
	// used up the once-only watch before recordObservation ran for job-race-2:
	// first worker consumes the watch cleanly.
	testutil.FailErr(t, "OnWorkerComplete job-race-1", bridge.OnWorkerComplete(ctx, "job-race-1", api.WorkerResult{Summary: "done 1"}))
	if workers.wakes != 0 {
		t.Fatalf("plain wakes after first worker = %d, want 0 (first worker wakes through watch)", workers.wakes)
	}
	view, err := ws.Inspect(ctx, owner, rec.Handle)
	testutil.FailErr(t, "inspect watch after first worker", err)
	if view.LatestMatch == nil || view.State != watch.StateTerminal {
		t.Fatalf("watch after first worker = state:%q match:%+v, want terminal with match", view.State, view.LatestMatch)
	}

	// Second worker arrives while an expired watch is still state=live in DB:
	// liveSessionWatches selects it, recordObservation declines without error -> must wake plainly.
	clock := ws.Clock().(*testutil.FakeClock)
	expRec, err := ws.Register(ctx, watch.RegisterRequest{
		Owner: owner, Delivery: watch.DeliveryWake, Repeat: false,
		ExpiresAt:  clock.Now().Add(2 * time.Minute),
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done"}},
	})
	testutil.FailErr(t, "register expiring watch", err)
	clock.Advance(3 * time.Minute)

	bridge.Results = stubBridgeResults{db: database, task: workeroutcomes.SummaryInput{
		JobID: "job-race-2", ProjectID: testdbseed.DefaultProjectID, ParentSessionID: owner.SessionID, ChildSessionID: "child-job-race-2",
	}}
	testutil.FailErr(t, "OnWorkerComplete job-race-2", bridge.OnWorkerComplete(ctx, "job-race-2", api.WorkerResult{Summary: "done 2"}))
	if workers.wakes != 1 {
		t.Fatalf("plain wakes after declined watch = %d, want 1 (unclaimed worker must wake parent plainly)", workers.wakes)
	}
	expView, err := ws.Inspect(ctx, owner, expRec.Handle)
	testutil.FailErr(t, "inspect expired watch", err)
	if expView.LatestMatch != nil {
		t.Fatalf("expired watch recorded unexpected match: %+v", expView.LatestMatch)
	}
}

func TestOutcomeBridgeWatchCanceledBetweenFailureAndRetryWakesPlain(t *testing.T) {
	database, clock, ws, bridge, workers, owner, _ := newOutcomeBridgeFixture(t, "bridge_cancel_before_retry.db", "job-cancel-retry")
	ctx := t.Context()

	rec, err := ws.Register(ctx, watch.RegisterRequest{
		Owner: owner, Delivery: watch.DeliveryWake,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"job-cancel-retry"}}},
	})
	testutil.FailErr(t, "register watch", err)

	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_match_cancel_retry
		BEFORE INSERT ON watch_matches
		WHEN NEW.watch_id = '`+rec.WatchID+`'
		BEGIN
			SELECT RAISE(ABORT, 'injected match failure before cancel');
		END`)
	testutil.FailErr(t, "create trigger", err)

	testutil.FailErr(t, "OnWorkerComplete", bridge.OnWorkerComplete(ctx, "job-cancel-retry", api.WorkerResult{Summary: "done"}))
	if workers.wakes != 0 {
		t.Fatalf("plain wakes immediately after failure = %d, want 0 (pending watch retry)", workers.wakes)
	}

	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_match_cancel_retry`)
	testutil.FailErr(t, "drop trigger", err)

	// Cancel the watch between failure and retry.
	_, err = ws.Cancel(ctx, owner, rec.Handle)
	testutil.FailErr(t, "cancel watch", err)

	clock.Advance(2 * time.Second)
	testutil.FailErr(t, "AdvanceDue after cancel", ws.AdvanceDue(ctx))
	if workers.wakes != 1 {
		t.Fatalf("plain wakes after retry found canceled watch = %d, want 1", workers.wakes)
	}
}

type flakyReadTaskResults struct {
	stubBridgeResults
	readErr error
}

func (f *flakyReadTaskResults) ReadTask(ctx context.Context, jobID string) (workeroutcomes.SummaryInput, bool, error) {
	if f.readErr != nil {
		return workeroutcomes.SummaryInput{}, false, f.readErr
	}
	return f.stubBridgeResults.ReadTask(ctx, jobID)
}

func TestOutcomeBridgePlainWakeRetriesWhenReadTaskFailsOnce(t *testing.T) {
	database, clock, ws, bridge, workers, owner, _ := newOutcomeBridgeFixture(t, "bridge_plain_wake_read_retry.db", "job-read-retry")
	ctx := t.Context()

	results := &flakyReadTaskResults{stubBridgeResults: bridge.Results.(stubBridgeResults)}
	bridge.Results = results

	rec, err := ws.Register(ctx, watch.RegisterRequest{
		Owner: owner, Delivery: watch.DeliveryWake,
		Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"job-read-retry"}}},
	})
	testutil.FailErr(t, "register watch", err)

	_, err = database.ExecContext(ctx, `CREATE TRIGGER fail_match_read_retry
		BEFORE INSERT ON watch_matches
		WHEN NEW.watch_id = '`+rec.WatchID+`'
		BEGIN
			SELECT RAISE(ABORT, 'injected match failure before cancel');
		END`)
	testutil.FailErr(t, "create trigger", err)

	testutil.FailErr(t, "OnWorkerComplete", bridge.OnWorkerComplete(ctx, "job-read-retry", api.WorkerResult{Summary: "done"}))
	if workers.wakes != 0 {
		t.Fatalf("plain wakes immediately after failure = %d, want 0", workers.wakes)
	}

	_, err = database.ExecContext(ctx, `DROP TRIGGER fail_match_read_retry`)
	testutil.FailErr(t, "drop trigger", err)

	_, err = ws.Cancel(ctx, owner, rec.Handle)
	testutil.FailErr(t, "cancel watch", err)

	// ReadTask fails on the first retry; the pending wake must stay queued for the next try.
	results.readErr = context.DeadlineExceeded
	clock.Advance(2 * time.Second)
	_ = ws.AdvanceDue(ctx)
	if workers.wakes != 0 {
		t.Fatalf("plain wakes while ReadTask failed = %d, want 0", workers.wakes)
	}

	results.readErr = nil
	clock.Advance(5 * time.Second)
	testutil.FailErr(t, "AdvanceDue after ReadTask recovers", ws.AdvanceDue(ctx))
	if workers.wakes != 1 {
		t.Fatalf("plain wakes after ReadTask recovered = %d, want 1", workers.wakes)
	}
}

func TestServeRunRefusedHTTPServerClosesListenerWithoutPanic(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())

	res := newRuntimeResources(t.Context())
	testutil.FailErr(t, "dispose device scope", res.lifecycle.Dispose(t.Context(), resourcelifecycle.DeviceScope()))

	app := &ServeApp{
		ListenAddr: "127.0.0.1:0",
		APIToken:   "test-real-shutdown-token",
		resources:  res,
	}
	if err := app.Run(t.Context()); err != nil {
		t.Fatalf("ServeApp.Run with disposed resources = %v, want nil", err)
	}
}
