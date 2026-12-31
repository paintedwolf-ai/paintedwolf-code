package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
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
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/resourcelifecycle"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/coordinatorcontrol"
	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workermessaging"
	"github.com/lycaon/lycaon/internal/workerrecords"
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

	startWatchWorker(t, database, parent.ID, "child-prod-1", "job-p1")
	finishWatchWorker(t, database, "job-p1", api.WorkerStatusComplete)

	clock := testutil.NewFakeClock(time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession:           repos.Sessions.Get,
				IsCoordinatorSession: func(context.Context, *api.Session) bool { return true },
				Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
					return settings.DefaultSessionLimits(), nil
				},
				ParentWorkerReading: watchParentReader(database),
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
	if !snap.HasWorkerCycle || len(snap.SettledWorkers) != 1 || snap.SettledWorkers[0].Status != api.WorkerSummaryStatusComplete {
		t.Fatalf("coordinator watch state = %+v", snap)
	}
	if settled := snap.SettledWorkers[0]; settled.JobID != "job-p1" || settled.WorkerHandle != "worker-job-p1" {
		t.Fatalf("settled worker of %s = %+v, want worker-job-p1 and its job", parent.ID, settled)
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
	mgr.Coordinator.Workers.OnWatchRunning(t.Context(), parent.ID, "job-1", watchkind.WorkerEventNotice, "notice", "occ-1", "working")
	_ = mgr.Coordinator.Scans.OnWatchScanFinished(t.Context(), parent.ID, api.CodeScan{
		ID:            "scan-1",
		Status:        api.CodeScanStatusComplete,
		Categories:    []api.ScanCategory{"security", "quality"},
		FindingsCount: 1,
	})
	testdbseed.InsertWorkerJob(t, database, "job-1", "child-bridge-1")
	jobOwner := watch.JobOwner("child-bridge-1", "job-1")
	jobOwner.ProjectID = testdbseed.DefaultProjectID
	jobWatch, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner: jobOwner, InvocationID: "retire-check",
		Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"cmd-retire"}}},
	})
	testutil.FailErr(t, "register a watch of the job", err)
	testutil.FailErr(t, "settle canceled job-1", b.workerRuntime.Cancel.OnJobSettled(t.Context(), "child-bridge-1", "job-1"))
	if view, err := ws.Inspect(t.Context(), jobOwner, jobWatch.Handle); err != nil || view.State != watch.StateTerminal {
		t.Fatalf("watch of a canceled job with no next round = %+v, err %v", view, err)
	}

	bridge := &worker.SessionOutcomeBridge{}
	bindWorkerOutcomeWatches(b, bridge)
	testutil.FailErr(t, "settle job-1", bridge.OnJobSettled(t.Context(), "child-bridge-1", "job-1"))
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
		_, err := bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-"+st, st, "done")
		testutil.FailErr(t, "report "+st, err)
	}
	told, err := bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-unknown", "future_unknown", "done")
	testutil.FailErr(t, "reject unknown status", err)
	if told {
		t.Fatal("unknown summary status must be rejected")
	}

	_, err = bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, "job-failed", "failed", "done")
	testutil.FailErr(t, "repeat failed job", err)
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
				State:           api.WorkerStateAsking,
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
	reading.Workers = []workeroutcomes.WorkerReading{
		{Key: workeroutcomes.WorkerRoundKey{WorkerName: "reader", JobID: "q"}, State: api.WorkerStateRecovering, Reason: workerstate.ReasonUnreadable, Queued: true, RoundOpen: true},
		{Key: workeroutcomes.WorkerRoundKey{WorkerName: "writer", JobID: "r"}, State: api.WorkerStateWorking},
	}
	snap, err = lookupCoordinatorWatchState(b, t.Context(), parent.ID)
	testutil.FailErr(t, "blocked snapshot", err)
	if snap.AllWorkersIdle || snap.WholeSetInterruptReason != workeroutcomes.WaitInterruptInstructions || len(snap.WholeSetInterruptHandles) != 1 || snap.WholeSetInterruptHandles[0] != "reader" {
		t.Fatalf("blocked workers=%+v", snap)
	}

}

// For every job status, a watch armed before the round ended and one armed after
// it report the same match, and neither reports a round that has not ended.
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
				Limits: func(context.Context, *api.Session) (settings.SessionLimits, error) {
					return settings.DefaultSessionLimits(), nil
				},
				ParentWorkerReading: watchParentReader(database),
			}
		},
	})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)
	b := newTestWatchProducerBuilder(t, database, repos, processcontrol.New(database, repos.Sessions, nil, nil, nil), rt)
	wireWatchProducers(b, ws)
	bridge := &worker.SessionOutcomeBridge{}
	bindWorkerOutcomeWatches(b, bridge)

	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: parent.ProjectID, SessionID: parent.ID}
	register := func(phase, job string) string {
		t.Helper()
		receipt, err := ws.Register(t.Context(), watch.RegisterRequest{
			Owner: owner, InvocationID: phase + "-" + job,
			Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{job}}},
		})
		testutil.FailErr(t, "register worker watch", err)
		return receipt.Handle
	}
	match := func(handle string) (outcome, occurrence string) {
		t.Helper()
		view, err := ws.Inspect(t.Context(), owner, handle)
		testutil.FailErr(t, "inspect worker watch", err)
		if view.LatestMatch == nil {
			return "", ""
		}
		return view.LatestMatch.Outcome, view.LatestMatch.OccurrenceID
	}
	for _, status := range api.AllWorkerStatusValues() {
		job := "job-" + string(status)
		startWatchWorker(t, database, parent.ID, "", job)
		live := register("live", job)
		if status.IsTerminal() {
			finishWatchWorker(t, database, job, status)
			told, err := bridge.OnWorkerWatchTerminal(t.Context(), parent.ID, job, string(status), "done")
			testutil.FailErr(t, "report worker terminal", err)
			if !told {
				t.Errorf("%s: the end of the round reached no watch", status)
			}
		} else {
			setWatchJobStatus(t, database, job, status)
		}
		liveOutcome, liveOccurrence := match(live)
		outcome, occurrence := match(register("replay", job))
		if (outcome != "") != status.IsTerminal() || outcome != liveOutcome || occurrence != liveOccurrence {
			t.Errorf("%s: replay (%q, %q), live (%q, %q)", status, outcome, occurrence, liveOutcome, liveOccurrence)
		}
	}
}

// watchParentReader reads a coordinator's workers the way the host does.
func watchParentReader(database *db.Store) func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
	tasks := worker.NewSQLServices(database, 8).Tasks
	return workeroutcomes.NewState(workeroutcomes.StatePorts{
		Workers: tasks,
		WorkerFacts: workeroutcomes.WorkerFactsPort{
			Records: workerrecords.New(database), Decisions: sessiondecisions.NewSQL(database),
		},
	}).ReadParent
}

func watchCoordinator(parentID string) workerrecords.Actor {
	return workerrecords.Actor{SessionID: parentID, Role: workerrecords.RoleCoordinator, PrincipalID: parentID}
}

// startWatchWorker admits a new worker's first round, which runs the given job.
func startWatchWorker(t *testing.T, database *db.Store, parentID, childID, jobID string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'implementer', 'running', 'work', 'work', '2026-05-01T10:00:00Z')`,
		jobID, testdbseed.DefaultProjectID, parentID, db.NullString(childID))
	testutil.FailErr(t, "insert "+jobID, err)
	records := workerrecords.New(database)
	created, err := records.CreateWorker(t.Context(), watchCoordinator(parentID), workerrecords.Op{ID: "create-" + jobID}, workerrecords.WorkerSpec{
		Name: "worker-" + jobID, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childID,
	})
	testutil.FailErr(t, "create worker for "+jobID, err)
	_, err = records.AdmitRound(t.Context(), watchCoordinator(parentID), workerrecords.Op{ID: "admit-" + jobID}, created.WorkerID,
		workerrecords.RoundSpec{JobID: jobID, ExecutionTarget: string(api.ExecutionTargetLocal)})
	testutil.FailErr(t, "admit round for "+jobID, err)
}

func setWatchJobStatus(t *testing.T, database *db.Store, jobID string, status api.WorkerStatus) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), "UPDATE worker_jobs SET status = ?1, hold_reason = iif(?1 = 'held', 'pause', '') WHERE id = ?2", status, jobID)
	testutil.FailErr(t, "set status of "+jobID, err)
}

// finishWatchWorker ends the round of a job that ended.
func finishWatchWorker(t *testing.T, database *db.Store, jobID string, status api.WorkerStatus) {
	t.Helper()
	setWatchJobStatus(t, database, jobID, status)
	_, err := db.New(database).SettleWorkerRoundByJob(t.Context(), db.SettleWorkerRoundByJobParams{
		SettledAt: db.NullString("2026-05-01T12:00:00Z"), JobID: jobID,
	})
	testutil.FailErr(t, "settle round of "+jobID, err)
}

type generatedWatchBridgeResults struct {
	tasks map[string]workeroutcomes.SummaryInput
}

func (g *generatedWatchBridgeResults) TaskByID(_ context.Context, jobID string) (workeroutcomes.SummaryInput, bool, error) {
	task, ok := g.tasks[jobID]
	return task, ok, nil
}

func (*generatedWatchBridgeResults) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, result api.WorkerResult) (string, error) {
	return result.Status, nil
}

func (*generatedWatchBridgeResults) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}

func (*generatedWatchBridgeResults) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}

func (*generatedWatchBridgeResults) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}

// Over generated histories of parts, completions, refusals, failures, and
// instructions, a next_worker_done watch naming the worker gives the same
// answer whether it was armed before or after each step.
func TestNextWorkerDoneWatchMatchesBeforeOrAfterAcrossGeneratedHistories(t *testing.T) {
	refusals := []api.WorkerRoundNextRefused{
		api.WorkerRoundNextRefusedResultsWaiting,
		api.WorkerRoundNextRefusedSpendLimit,
		api.WorkerRoundNextRefusedWorkflowStopped,
		api.WorkerRoundNextRefusedApprovalWithdrawn,
		api.WorkerRoundNextRefusedWriteOverlap,
		api.WorkerRoundNextRefusedInstructionsUnreadable,
	}

	database := testdbfixture.Open(t, "watch_histories.db")
	rootDir := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, rootDir)
	repos := sessionstore.NewSQL(database)
	records := workerrecords.New(database)
	clock := testutil.NewFakeClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{
		LoopWakeDeps: func() loopwake.LoopDeps {
			return loopwake.LoopDeps{
				GetSession:          repos.Sessions.Get,
				ParentWorkerReading: watchParentReader(database),
			}
		},
	})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	res := newRuntimeResources(t.Context())
	t.Cleanup(func() { _ = (&ServeApp{resources: res}).Close() })
	b := &serveBuilder{
		startup: startupBootstrap{ctx: t.Context(), resources: res},
		storage: persistence.Runtime{Database: database, Sessions: repos},
		boards:  &boards.Runtime{WorkerRecords: records},
		server:  server.Runtime{Coordinator: rt},
	}
	wireWatchProducers(b, ws)

	results := &generatedWatchBridgeResults{tasks: map[string]workeroutcomes.SummaryInput{}}
	bridge := &worker.SessionOutcomeBridge{Results: results}
	bindWorkerOutcomeWatches(b, bridge)

	q := db.New(database)
	ctx := t.Context()

	const numHistories = 30
	for seed := int64(1); seed <= numHistories; seed++ {
		runGeneratedWatchHistory(t, ctx, database, repos, q, records, ws, clock, results, bridge, refusals, seed)
	}
}

func runGeneratedWatchHistory(
	t *testing.T,
	ctx context.Context,
	database *db.Store,
	repos *sessionstore.Repositories,
	q *db.Queries,
	records *workerrecords.Store,
	ws *watch.Store,
	clock *testutil.FakeClock,
	results *generatedWatchBridgeResults,
	bridge *worker.SessionOutcomeBridge,
	refusals []api.WorkerRoundNextRefused,
	seed int64,
) {
	t.Helper()
	rng := rand.New(rand.NewSource(seed * 9973))
	parent, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create parent session", err)
	childID := fmt.Sprintf("child-watch-%d", seed)
	testdbseed.InsertChildSession(t, database, childID, parent.ID)

	const workerName = "impl-worker"
	created, err := records.CreateWorker(ctx, watchCoordinator(parent.ID), workerrecords.Op{ID: fmt.Sprintf("create-%d", seed)}, workerrecords.WorkerSpec{
		Name: workerName, AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: childID,
	})
	testutil.FailErr(t, "create worker", err)
	workerID := created.WorkerID

	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: parent.ID}
	armWatch := func(invID string) watch.RegisterReceipt {
		t.Helper()
		rec, rErr := ws.Register(ctx, watch.RegisterRequest{
			Owner:        owner,
			InvocationID: invID,
			Conditions:   []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{workerName}}},
		})
		testutil.FailErr(t, "register watch "+invID, rErr)
		return rec
	}
	cancelWatch := func(rec watch.RegisterReceipt) {
		t.Helper()
		_, _ = ws.Cancel(ctx, owner, rec.Handle)
	}

	round := 0
	admitRound := func(status api.WorkerStatus, startedBy api.WorkerRoundStartedBy) string {
		t.Helper()
		round++
		jobID := fmt.Sprintf("job-s%d-r%d", seed, round)
		ts := clock.Now().UTC().Format(time.RFC3339)
		_, err := database.ExecContext(ctx, `INSERT INTO worker_jobs
			(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
			VALUES (?, ?, ?, ?, 'implementer', ?, 'work', 'work', ?)`,
			jobID, testdbseed.DefaultProjectID, parent.ID, childID, string(status), ts)
		testutil.FailErr(t, "insert worker job", err)
		_, err = records.AdmitRound(ctx, watchCoordinator(parent.ID), workerrecords.Op{ID: "admit-" + jobID}, workerID,
			workerrecords.RoundSpec{JobID: jobID, StartedBy: startedBy, ExecutionTarget: string(api.ExecutionTargetLocal)})
		testutil.FailErr(t, "admit worker round", err)
		results.tasks[jobID] = workeroutcomes.SummaryInput{
			ParentSessionID: parent.ID,
			ChildSessionID:  childID,
			JobID:           jobID,
			WorkerRecordID:  workerID,
			Round:           round,
		}
		return jobID
	}

	// Start round 1 (queued or running).
	initStatus := api.WorkerStatusRunning
	if rng.Intn(2) == 0 {
		initStatus = api.WorkerStatusPending
	}
	activeJobID := admitRound(initStatus, api.WorkerRoundStartedByDispatch)

	// Armed watch while round 1 is active must not match immediately.
	afterStart := armWatch(fmt.Sprintf("s%d-start-after", seed))
	if afterStart.PendingMatches != 0 {
		t.Fatalf("seed=%d: watch armed while round 1 %s matched immediately", seed, initStatus)
	}
	cancelWatch(afterStart)

	steps := 6 + rng.Intn(7)
	for step := 0; step < steps; step++ {
		clock.Advance(time.Second)
		ts := clock.Now().UTC().Format(time.RFC3339)

		if activeJobID == "" {
			// Worker is currently stopped (after complete, refused part, or failure).
			// Coordinator instructs a new round (pending or running).
			nextStatus := api.WorkerStatusRunning
			if rng.Intn(2) == 0 {
				nextStatus = api.WorkerStatusPending
			}
			activeJobID = admitRound(nextStatus, api.WorkerRoundStartedByInstruction)
			// Watch armed after instruction while the new round is queued/running must NOT match old settled rounds.
			afterInstr := armWatch(fmt.Sprintf("s%d-step%d-instr-after", seed, step))
			if afterInstr.PendingMatches != 0 {
				t.Fatalf("seed=%d step=%d: watch armed after instruction (%s) spuriously matched earlier round", seed, step, nextStatus)
			}
			cancelWatch(afterInstr)
			continue
		}

		// Worker has an active round. Arm a watch BEFORE the round settles.
		beforeRec := armWatch(fmt.Sprintf("s%d-step%d-before", seed, step))
		if beforeRec.PendingMatches != 0 {
			t.Fatalf("seed=%d step=%d: before-watch matched while round %d (%s) was still active", seed, step, round, activeJobID)
		}

		// Pick an outcome: 0=continuing part, 1=refused part, 2=complete, 3=failure.
		action := rng.Intn(4)
		var wantMatch bool
		var wantOutcome, wantStatus string
		activeJobID, wantMatch, wantOutcome, wantStatus = settleGeneratedWatchStep(
			t, ctx, database, q, bridge, rng, refusals,
			seed, step, round, action, ts, activeJobID, armWatch, cancelWatch, admitRound,
		)

		// Inspect the watch armed BEFORE the step.
		beforeView, err := ws.Inspect(ctx, owner, beforeRec.Handle)
		testutil.FailErr(t, "inspect before-watch", err)
		beforeMatched := beforeView.PendingMatches > 0

		// Arm a fresh watch AFTER the step.
		afterRec := armWatch(fmt.Sprintf("s%d-step%d-after", seed, step))
		afterView, err := ws.Inspect(ctx, owner, afterRec.Handle)
		testutil.FailErr(t, "inspect after-watch", err)
		afterMatched := afterView.PendingMatches > 0

		if beforeMatched != wantMatch || afterMatched != wantMatch {
			t.Fatalf("seed=%d step=%d action=%d: beforeMatched=%v afterMatched=%v, want %v",
				seed, step, action, beforeMatched, afterMatched, wantMatch)
		}
		if wantMatch {
			if beforeView.LatestMatch == nil || afterView.LatestMatch == nil {
				t.Fatalf("seed=%d step=%d: missing latest match (before=%+v after=%+v)", seed, step, beforeView.LatestMatch, afterView.LatestMatch)
			}
			if beforeView.LatestMatch.OccurrenceID != afterView.LatestMatch.OccurrenceID {
				t.Fatalf("seed=%d step=%d: occurrence mismatch before=%q after=%q",
					seed, step, beforeView.LatestMatch.OccurrenceID, afterView.LatestMatch.OccurrenceID)
			}
			if beforeView.LatestMatch.Outcome != wantOutcome || afterView.LatestMatch.Outcome != wantOutcome {
				t.Fatalf("seed=%d step=%d: outcome mismatch before=%q after=%q want=%q",
					seed, step, beforeView.LatestMatch.Outcome, afterView.LatestMatch.Outcome, wantOutcome)
			}
			var evidence map[string]any
			testutil.FailErr(t, "unmarshal after evidence", json.Unmarshal(afterView.LatestMatch.Evidence, &evidence))
			if gotStatus, _ := evidence["status"].(string); gotStatus != wantStatus {
				t.Fatalf("seed=%d step=%d: after status=%q want=%q", seed, step, gotStatus, wantStatus)
			}
		}

		cancelWatch(beforeRec)
		cancelWatch(afterRec)
	}
}

func settleGeneratedWatchStep(
	t *testing.T,
	ctx context.Context,
	database *db.Store,
	q *db.Queries,
	bridge *worker.SessionOutcomeBridge,
	rng *rand.Rand,
	refusals []api.WorkerRoundNextRefused,
	seed int64,
	step, round, action int,
	ts, settledJobID string,
	armWatch func(string) watch.RegisterReceipt,
	cancelWatch func(watch.RegisterReceipt),
	admitRound func(api.WorkerStatus, api.WorkerRoundStartedBy) string,
) (nextActiveJobID string, wantMatch bool, wantOutcome, wantStatus string) {
	t.Helper()
	switch action {
	case 0: // Continuing part: next_round admitted, worker keeps going.
		nextOrd := round + 1
		resObj := api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			NextRound:        nextOrd,
			Summary:          "part delivered",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		}
		resBytes, _ := json.Marshal(resObj)
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`,
			string(resBytes), ts, settledJobID)
		testutil.FailErr(t, "update continuing part job", err)
		_, err = q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(ts),
			NextRound: sql.NullInt64{Int64: int64(nextOrd), Valid: true},
			JobID:     settledJobID,
		})
		testutil.FailErr(t, "settle continuing part round", err)

		midRec := armWatch(fmt.Sprintf("s%d-step%d-part-mid", seed, step))
		if midRec.PendingMatches != 0 {
			t.Fatalf("seed=%d step=%d: watch armed after continuing part (before next round row) matched", seed, step)
		}
		cancelWatch(midRec)

		nextStatus := api.WorkerStatusRunning
		if rng.Intn(2) == 0 {
			nextStatus = api.WorkerStatusPending
		}
		nextActiveJobID = admitRound(nextStatus, api.WorkerRoundStartedByContinuation)
		testutil.FailErr(t, "deliver continuing part", bridge.OnWorkerComplete(ctx, settledJobID, resObj))
		return nextActiveJobID, false, "", ""

	case 1: // Refused part: next_refused stopped the worker.
		refusal := refusals[rng.Intn(len(refusals))]
		resObj := api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusPartial),
			NextRefused:      refusal,
			Summary:          "part refused: " + string(refusal),
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "partial"},
		}
		resBytes, _ := json.Marshal(resObj)
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`,
			string(resBytes), ts, settledJobID)
		testutil.FailErr(t, "update refused part job", err)
		_, err = q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt:   db.NullString(ts),
			NextRefused: string(refusal),
			JobID:       settledJobID,
		})
		testutil.FailErr(t, "settle refused part round", err)
		testutil.FailErr(t, "deliver refused part", bridge.OnWorkerComplete(ctx, settledJobID, resObj))
		return "", true, "satisfied", string(api.WorkerSummaryStatusPartial)

	case 2: // Complete: worker finished.
		resObj := api.WorkerResult{
			Status:           string(api.WorkerSummaryStatusComplete),
			Summary:          "round complete",
			CompletionReport: &api.WorkerCompletionReport{LegStatus: "complete"},
		}
		resBytes, _ := json.Marshal(resObj)
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'complete', result_json = ?, completed_at = ? WHERE id = ?`,
			string(resBytes), ts, settledJobID)
		testutil.FailErr(t, "update complete job", err)
		_, err = q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(ts),
			JobID:     settledJobID,
		})
		testutil.FailErr(t, "settle complete round", err)
		testutil.FailErr(t, "deliver complete", bridge.OnWorkerComplete(ctx, settledJobID, resObj))
		return "", true, "satisfied", string(api.WorkerSummaryStatusComplete)

	default: // Failure: worker failed.
		_, err := database.ExecContext(ctx, `UPDATE worker_jobs SET status = 'failed', error = 'worker failed', completed_at = ? WHERE id = ?`,
			ts, settledJobID)
		testutil.FailErr(t, "update failed job", err)
		_, err = q.SettleWorkerRoundByJob(ctx, db.SettleWorkerRoundByJobParams{
			SettledAt: db.NullString(ts),
			JobID:     settledJobID,
		})
		testutil.FailErr(t, "settle failed round", err)
		testutil.FailErr(t, "deliver failure", bridge.OnWorkerFailed(ctx, settledJobID, errors.New("worker failed")))
		return "", true, "failed", string(api.WorkerSummaryStatusFailed)
	}
}

func projectWatchAuthority(t *testing.T, database *db.Store) watch.Authority {
	t.Helper()
	authority, err := watch.ProjectAuthority(t.Context(), database, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "read project watch authority", err)
	return authority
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
				var settledAt, checkpoint, nextRound any
				if r.status != "pending" {
					settledAt, checkpoint = "2026-12-21T12:01:00Z", ""
				}
				if r.hasNext {
					nextRound = ordinal + 1
				}
				_, err = database.ExecContext(t.Context(), `INSERT INTO worker_rounds
					(worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, checkpoint_id, started_by, next_round)
					VALUES ('w-1', ?, ?, 'local', 'op-' || ?, '2026-12-21T12:00:00Z', ?, ?, 'dispatch', ?)`,
					ordinal, jobID, jobID, settledAt, checkpoint, nextRound)
				testutil.FailErr(t, "insert round for "+jobID, err)
			}

			ws := watch.NewStore(database, testutil.NewFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)), watch.ProjectRootAuthority(database))
			rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
			rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)
			delivery := &workermessaging.Delivery{}
			b := &serveBuilder{
				startup:       startupBootstrap{ctx: t.Context(), resources: newRuntimeResources(t.Context())},
				storage:       persistence.Runtime{Database: database, Sessions: repos},
				boards:        &boards.Runtime{WorkerMessages: delivery},
				workerRuntime: &workerruntime.Runtime{Cancel: &worker.CancelService{}},
				server:        server.Runtime{Coordinator: rt},
			}
			wireWatchProducers(b, ws)
			bridge := &worker.SessionOutcomeBridge{}
			bindWorkerOutcomeWatches(b, bridge)
			authority := projectWatchAuthority(t, database)
			sub, err := ws.Register(t.Context(), watch.RegisterRequest{
				Owner:      watch.Owner{Kind: watch.OwnerJob, ProjectID: testdbseed.DefaultProjectID, SessionID: childID, WorkerJobID: "job-1"},
				Authority:  authority,
				Delivery:   watch.DeliveryCollect,
				Repeat:     true,
				Conditions: []awaitstore.Condition{{Kind: "file_change", Root: authority.Roots[0].RootID, Path: "src"}},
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

func (s stubAppWatchResultProjection) TaskByID(_ context.Context, jobID string) (workeroutcomes.SummaryInput, bool, error) {
	task, ok := s.tasks[jobID]
	return task, ok, nil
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
		(worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, checkpoint_id, started_by, next_round)
		VALUES ('w-fault', 1, 'job-fault-1', 'local', 'op-rf1', '2026-12-21T12:00:00Z', '2026-12-21T12:01:00Z', '', 'dispatch', 2),
		       ('w-fault', 2, 'job-fault-2', 'local', 'op-rf2', '2026-12-21T12:01:00Z', NULL, NULL, 'continuation', NULL)`)
	testutil.FailErr(t, "insert worker rounds", err)

	clock := testutil.NewFakeClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))
	ws := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)

	b := &serveBuilder{
		startup:       startupBootstrap{ctx: t.Context(), resources: newRuntimeResources(t.Context())},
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
	authority := projectWatchAuthority(t, database)
	sub, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      r1Owner,
		Authority:  authority,
		Delivery:   watch.DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Root: authority.Roots[0].RootID, Path: "src"}},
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

	// Fault 2: a failed write anywhere in the hand-over, its event included, must fail delivery and move nothing.
	for _, write := range []string{"UPDATE ON watch_registrations", "INSERT ON watch_project_sequences"} {
		_, err = database.ExecContext(t.Context(), `CREATE TRIGGER fail_watch_transfer
			BEFORE `+write+`
			BEGIN SELECT RAISE(ABORT, 'injected transfer write fault'); END`)
		testutil.FailErr(t, "inject transfer fault on "+write, err)
		err = bridge.OnWorkerComplete(t.Context(), "job-fault-1", api.WorkerResult{Status: string(api.WorkerSummaryStatusPartial)})
		_, dropErr := database.ExecContext(t.Context(), `DROP TRIGGER fail_watch_transfer`)
		testutil.FailErr(t, "drop transfer fault on "+write, dropErr)
		if err == nil {
			t.Fatalf("OnWorkerComplete succeeded although %s failed", write)
		}
		liveR1, err = ws.LiveSubscriptionHandles(t.Context(), r1Owner)
		testutil.FailErr(t, "live handles after transfer fault", err)
		if len(liveR1) != 1 || liveR1[0] != sub.Handle {
			t.Fatalf("after %s failed, job-fault-1 holds %+v, want %s", write, liveR1, sub.Handle)
		}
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
	_, dropErr := database.ExecContext(t.Context(), `DROP TRIGGER fail_watch_retire`)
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
	parent, err := built.Sessions.Store.Sessions.Create(t.Context(), api.CreateSessionRequest{ProjectID: testdbseed.DefaultProjectID, Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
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
		{"job-open-1", "running"},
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
		(worker_id, ordinal, job_id, execution_target, operation_id, created_at, settled_at, checkpoint_id, started_by, next_round)
		VALUES ('w-open', 1, 'job-open-1', 'local', 'op-ro1', '2026-12-21T12:00:00Z', '2026-12-21T12:01:00Z', '', 'dispatch', 2),
		       ('w-open', 2, 'job-open-2', 'local', 'op-ro2', '2026-12-21T12:01:00Z', NULL, NULL, 'continuation', NULL)`)
	testutil.FailErr(t, "insert worker rounds", err)

	ws := built.CoordinatorRuntime.CoordinatorLoop().Waits.Subscriptions.WatchStore()
	if ws == nil {
		t.Fatal("expected watch store wired by Build")
	}
	authority := projectWatchAuthority(t, sqlDB)
	sub, err := ws.Register(t.Context(), watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerJob, ProjectID: testdbseed.DefaultProjectID, SessionID: childID, WorkerJobID: "job-open-1"},
		Authority:  authority,
		Delivery:   watch.DeliveryCollect,
		Repeat:     true,
		Conditions: []awaitstore.Condition{{Kind: "file_change", Root: authority.Roots[0].RootID, Path: "src"}},
	})
	testutil.FailErr(t, "register round 1 subscription", err)
	_, err = sqlDB.ExecContext(t.Context(), "UPDATE worker_jobs SET status='complete' WHERE id='job-open-1'")
	testutil.FailErr(t, "end round 1", err)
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
	if len(frame.Frame.CarriedSubscriptions) != 1 || frame.Frame.CarriedSubscriptions[0] != sub.Handle {
		t.Fatalf("expected RoundFrame.CarriedSubscriptions [%s], got %+v", sub.Handle, frame.Frame.CarriedSubscriptions)
	}
	block, err := inject.RenderWorkerRoundBlock(t.Context(), built.Workers.InjectRenderer, childID, frame.Frame)
	testutil.FailErr(t, "render round 2 opening", err)
	if !strings.Contains(block.Header, sub.Handle) {
		t.Fatalf("expected round 2 opening to name live subscription %s, got %q", sub.Handle, block.Header)
	}
	if !strings.Contains(block.Header, "Background processes from the previous round have ended.") {
		t.Fatalf("expected round 2 opening to state previous round processes ended, got %q", block.Header)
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
