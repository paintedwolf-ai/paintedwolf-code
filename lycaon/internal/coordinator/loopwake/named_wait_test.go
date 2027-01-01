package loopwake_test

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerstate"
	"github.com/lycaon/lycaon/pkg/api"
)

type namedWait struct {
	t               *testing.T
	db              *testdbfixture.FailOnce
	loop            *loopwake.LoopEngine
	leases          *awaitstore.Store
	records         *workerrecords.Store
	queue           *worker.SQLQueue
	tasks           *worker.TaskReads
	actor           workerrecords.Actor
	caller          tools.InvocationIdentity
	repair          string
	nameUnavailable atomic.Bool
	afterReading    func()
}

func newNamedWait(t *testing.T) *namedWait {
	t.Helper()
	return newNamedWaitProfile(t, nil)
}

func newNamedWaitProfile(t *testing.T, profile *sandbox.ToolProfile) *namedWait {
	t.Helper()
	store := testdbfixture.Open(t, "named-wait.db")
	testdbseed.InsertSession(t, store, "other", testdbseed.DefaultProjectID)
	if profile == nil {
		testdbseed.InsertSession(t, store, "parent", testdbseed.DefaultProjectID)
	} else {
		testdbseed.InsertChildSession(t, store, "parent", "other")
	}
	database := &testdbfixture.FailOnce{Handle: store}
	services := worker.NewSQLServices(database, 8)
	f := &namedWait{
		t: t, db: database, loop: loopwake.NewLoopEngine(), leases: &awaitstore.Store{DB: store},
		records: workerrecords.New(database), queue: services.Queue, tasks: services.Tasks,
		caller: tools.InvocationIdentity{SessionID: "parent", ProjectID: testdbseed.DefaultProjectID, Agent: "coordinator"},
		actor:  workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"},
	}
	if profile != nil {
		f.caller.Agent = profile.ID
		f.caller.ParentSessionID = "other"
		f.caller.WorkerJobID = f.job("", "parent", "owner", "other")
	}
	t.Cleanup(func() { f.loop.ForgetSession(context.Background(), "parent") })
	deps := loopwake.LoopDeps{
		GetSession: func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id, ProjectID: testdbseed.DefaultProjectID, Status: api.SessionStatusIdle}, nil
		},
		ParentWorkerReading: func(ctx context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
			reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
				ProjectID: sess.ProjectID, CoordinatorSessionID: sess.ID, WorkerEnabled: true,
				Ledger: f.tasks,
				Facts: workeroutcomes.WorkerFactsPort{
					Records: f.records,
					Readiness: func(_ context.Context, _ workerrecords.Actor, id string) (workerstate.RecoveryCause, error) {
						if id == f.repair {
							return workerstate.RecoveryNeeded, nil
						}
						return workerstate.NoRecovery, nil
					},
				},
			})
			if change := f.afterReading; change != nil {
				f.afterReading = nil
				change()
			}
			return reading, err
		},
		RunWaitResume: func(_ context.Context, _ string, delivery loopwake.WaitDelivery) (*promptresult.Result, error) {
			if f.caller.WorkerJobID != "" {
				t.Errorf("worker wait %s resumed the coordinator", delivery.LeaseID)
			}
			if delivery.Admitted != nil {
				_ = delivery.Admitted()
			}
			return &promptresult.Result{}, nil
		},
	}
	deps.WorkerName = func(ctx context.Context, id string) (string, error) {
		if f.nameUnavailable.Load() {
			f.db.Arm("GetWorkerJobNames", 1)
		}
		names, _, err := f.records.NamesByJob(ctx, id)
		return names.Worker, err
	}
	f.loop.SetDeps(deps)
	f.loop.Subscriptions.Connect(loopwake.WaitDeps{
		WaitReports: worker.DefaultWorkersConfig().Wait, Store: f.leases,
		Watches: watch.NewStore(store, testutil.NewFakeClock(time.Now()), watch.ProjectRootAuthority(store)),
	})
	return f
}

func (f *namedWait) add(name string) string {
	t := f.t
	t.Helper()
	testdbseed.InsertChildSession(t, f.db, "child-"+name, "parent")
	w, err := f.records.CreateWorker(t.Context(), f.actor, workerrecords.Op{ID: "create-" + name}, workerrecords.WorkerSpec{
		Name: name, ChildSessionID: "child-" + name, AgentType: "path-explorer", ScopeMode: "read",
	})
	testutil.FailErr(t, "create worker", err)
	return w.WorkerID
}

func (f *namedWait) job(workerID, child, id, parent string) string {
	t := f.t
	t.Helper()
	job, err := f.queue.Enqueue(t.Context(), api.WorkerTask{
		ID: id, ProjectID: testdbseed.DefaultProjectID, ParentSessionID: parent, ChildSessionID: child,
		AgentType: "path-explorer", Prompt: "read file", Brief: "read file",
		Scope: &api.TaskScope{Mode: api.TaskScopeModeRead}, ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue job", err)
	if workerID != "" {
		_, err = f.records.AdmitRound(t.Context(), f.actor, workerrecords.Op{ID: "admit-" + job}, workerID, workerrecords.RoundSpec{JobID: job, ExecutionTarget: "local"})
		testutil.FailErr(t, "admit round", err)
	}
	return job
}

// waitOnReader stores the wait for reader and has the host take it up.
func (f *namedWait) waitOnReader() {
	f.t.Helper()
	f.arm()
	testutil.FailErr(f.t, "take up the wait", loopwake.RecoverWaitLeases(f.t.Context(), f.loop.Subscriptions, f.leases))
}

func (f *namedWait) arm() {
	_, err := f.leases.Arm(f.t.Context(), awaitstore.Lease{
		SessionID: "parent", ProjectID: testdbseed.DefaultProjectID, ProfileID: f.caller.Agent, WorkerJobID: f.caller.WorkerJobID, Reason: "wait",
		Deadline: time.Now().UTC().Add(time.Minute), Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{"reader"}}},
	})
	testutil.FailErr(f.t, "arm named lease", err)
}

func (f *namedWait) checkActive() {
	f.t.Helper()
	_, active, err := f.leases.ForSession(f.t.Context(), "parent")
	testutil.FailErr(f.t, "look up lease", err)
	if !active {
		f.t.Fatal("named lease ended before a matching event")
	}
}

func (f *namedWait) checkOutcome(want awaitstore.Outcome) {
	f.t.Helper()
	var raw string
	err := f.db.QueryRowContext(f.t.Context(), "SELECT winner_json FROM wait_leases WHERE session_id=? AND status='resolved'", "parent").Scan(&raw)
	testutil.FailErr(f.t, "read named lease outcome", err)
	var winner awaitstore.Condition
	testutil.FailErr(f.t, "decode named lease outcome", json.Unmarshal([]byte(raw), &winner))
	if winner.Outcome != want || winner.Kind != "next_worker_done" || len(winner.Handles) != 1 || winner.Handles[0] != "reader" {
		f.t.Fatalf("named lease winner=%+v, expected %s for reader", winner, want)
	}
}

func (f *namedWait) settle(job string) {
	t := f.t
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET status='complete', result_json='{"status":"complete"}', completed_at=? WHERE id=?`, now, job)
	testutil.FailErr(t, "complete job", err)
	_, err = f.db.ExecContext(t.Context(), "UPDATE worker_rounds SET settled_at=?, checkpoint_id='' WHERE job_id=?", now, job)
	testutil.FailErr(t, "settle round", err)
}

func TestNamedWaitRequiresCurrentRoundDuringRepair(t *testing.T) {
	f := newNamedWait(t)
	id := f.add("reader")
	old := f.job(id, "child-reader", "earlier", "parent")
	f.settle(old)
	current := f.job(id, "child-reader", "current", "parent")
	peer := f.add("peer")
	f.job(peer, "child-peer", "job-peer", "parent")
	f.arm()
	f.repair = peer
	if proj, ok, err := f.loop.Cycles.WholeSetWait(t.Context(), "parent", old); err == nil || ok || proj.Unknown == nil || proj.Unknown.Kind != workeroutcomes.ReadUnknownRecoveryRequired {
		t.Fatalf("repair read guard=%v error=%v", ok, err)
	}
	f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "parent", old)
	f.checkActive()
	f.repair = ""
	f.loop.Subscriptions.AskAgain(t.Context())
	f.checkActive()
	f.settle(current)
	f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "parent", current)
	f.checkOutcome(awaitstore.OutcomeSatisfied)
}
