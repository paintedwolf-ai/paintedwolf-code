package app

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

type namedWait struct {
	t               *testing.T
	db              *testdbfixture.FailOnce
	loop            *loopwake.LoopEngine
	leases          *awaitstore.Store
	reg             *tools.DefaultRegistry
	records         *workerrecords.Store
	queue           *worker.SQLQueue
	actor           workerrecords.Actor
	repair          string
	nameUnavailable atomic.Bool
	afterReading    func()
}

func newNamedWait(t *testing.T) *namedWait {
	t.Helper()
	store := testdbfixture.Open(t, "named-wait.db")
	testdbseed.InsertSession(t, store, "parent", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, store, "other", testdbseed.DefaultProjectID)
	database := &testdbfixture.FailOnce{Handle: store}
	f := &namedWait{
		t: t, db: database, loop: loopwake.NewLoopEngine(), leases: &awaitstore.Store{DB: store},
		reg: tools.NewDefaultRegistry(), records: workerrecords.New(database), queue: worker.NewSQLServices(database, 8).Queue,
		actor: workerrecords.Actor{SessionID: "parent", Role: workerrecords.RoleCoordinator, PrincipalID: "parent"},
	}
	t.Cleanup(func() { f.loop.ForgetSession(context.Background(), "parent") })
	outcomes := workeroutcomes.NewResults(workeroutcomes.ResultPorts{Tasks: f.queue})
	deps := loopwake.LoopDeps{
		GetSession: func(_ context.Context, id string) (*api.Session, error) {
			return &api.Session{ID: id, ProjectID: testdbseed.DefaultProjectID, Status: api.SessionStatusIdle}, nil
		},
		ParentWorkerReading: func(ctx context.Context, sess *api.Session) (workeroutcomes.ParentReading, error) {
			reading, err := workeroutcomes.ReadParent(ctx, workeroutcomes.ReadParentRequest{
				ProjectID: sess.ProjectID, CoordinatorSessionID: sess.ID, WorkerEnabled: true,
				Ledger: f.queue, BoundedLedger: f.queue.ParentReads,
				Facts: workeroutcomes.WorkerFactsPort{
					Records: f.records,
					Readiness: func(_ context.Context, _ workerrecords.Actor, id string) (bool, error) {
						return id == f.repair, nil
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
			if delivery.Admitted != nil {
				_ = delivery.Admitted()
			}
			return &promptresult.Result{}, nil
		},
	}
	deps.ObserveCompletion = outcomes.ObserveCompletion
	deps.WorkerName = func(ctx context.Context, id string) (string, error) {
		if f.nameUnavailable.Load() {
			f.db.Arm("GetWorkerJobNames", 1)
		}
		names, _, err := f.records.NamesByJob(ctx, id)
		return names.Worker, err
	}
	f.loop.SetDeps(deps)
	known := waitWorkerKnown(f.records, f.queue)
	watches := watch.NewStore(store, testutil.NewFakeClock(time.Now()), watch.ProjectRootAuthority(store))
	testutil.FailErr(t, "register wait", loopwake.RegisterWaitTool(f.reg, f.loop.Subscriptions, loopwake.WaitToolDeps{
		Store: f.leases, Watches: watches, WorkerKnown: known, RuntimeContext: t.Context(), WaitReports: worker.DefaultWorkersConfig().Wait,
	}))
	testutil.FailErr(t, "register watch", watch.RegisterWatchTools(f.reg, watch.ToolDeps{
		Store: watches, WorkerKnown: known,
	}))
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

func (f *namedWait) call(tool, name string) (string, error) {
	args := map[string]any{"conditions": []any{map[string]any{"kind": "next_worker_done", "handles": []any{name}}}}
	if tool == "wait" {
		args["timeout_ms"] = 60000
	}
	return f.reg.Run(f.t.Context(), tool, args, tools.ToolContext{Identity: tools.InvocationIdentity{
		SessionID: "parent", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "call-" + tool + "-" + name, Agent: "coordinator",
	}})
}

func TestWaitHandlesNameWorkersAndRoundlessJobs(t *testing.T) {
	f := newNamedWait(t)
	id := f.add("reader")
	job := f.job(id, "child-reader", "job-reader", "parent")
	f.job(f.add("peer"), "child-peer", "job-peer", "parent")
	local := f.job("", "", "standalone", "parent")
	other := f.job("", "", "foreign", "other")
	_, err := f.db.ExecContext(t.Context(), "UPDATE workers SET criteria_json='[null]' WHERE id=?", id)
	testutil.FailErr(t, "damage worker", err)
	for _, tool := range []string{"wait", "watch"} {
		t.Run(tool, func(t *testing.T) {
			for _, invalid := range []string{job, other, "missing"} {
				if _, err := f.call(tool, invalid); err == nil {
					t.Errorf("accepted %s", invalid)
				}
			}
			for n := 1; n <= 3; n++ {
				f.db.ArmAny(n)
				_, err := f.call(tool, local)
				if !f.db.Fired() || !testdbfixture.IsArmedFailure(err) {
					t.Errorf("lookup %d lost its read error: %v", n, err)
				}
				f.db.Disarm()
			}
			out, err := f.call(tool, "reader")
			testutil.FailErr(t, "select damaged worker", err)
			if tool == "wait" {
				var result loopwake.WaitToolResult
				testutil.FailErr(t, "decode wait", json.Unmarshal([]byte(out), &result))
				if result.Status != string(workeroutcomes.WaitInterruptInstructions) {
					t.Fatalf("wait=%+v", result)
				}
			}
		})
	}
	for _, name := range []string{local, "peer"} {
		_, err := f.call("watch", name)
		testutil.FailErr(t, "watch "+name, err)
	}
}

func (f *namedWait) arm() {
	_, err := f.leases.Arm(f.t.Context(), awaitstore.Lease{
		SessionID: "parent", ProjectID: testdbseed.DefaultProjectID, ProfileID: "coordinator", Reason: "wait",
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
	_, err = f.db.ExecContext(t.Context(), "UPDATE worker_rounds SET settled_at=? WHERE job_id=?", now, job)
	testutil.FailErr(t, "settle round", err)
}

func (f *namedWait) nudge(kind, job string) {
	ctx := f.t.Context()
	switch kind {
	case "round":
		f.loop.Nudges.NudgeWorkerRoundNotice(ctx, "parent", job, anchor.Envelope{})
	case "blocked":
		f.loop.Nudges.NudgeWorkerPrerequisiteBlocked(ctx, "parent", job, anchor.Envelope{})
	case "message":
		f.loop.Nudges.NudgeWorkerMessage(ctx, "parent", job)
	default:
		f.t.Fatalf("unknown nudge %q", kind)
	}
}

func TestNamedWaitRejectsEarlierNotices(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	for _, kind := range []string{"round", "blocked", "message"} {
		t.Run(kind, func(t *testing.T) {
			f := newNamedWait(t)
			id := f.add("reader")
			old := f.job(id, "child-reader", "earlier", "parent")
			f.arm()
			f.nameUnavailable.Store(true)
			f.nudge(kind, old)
			f.checkActive()
			if !f.db.Fired() {
				t.Fatal("notice did not encounter the unreadable name")
			}
			lease, _, err := f.leases.ForSession(t.Context(), "parent")
			testutil.FailErr(t, "read old lease", err)
			won, err := f.leases.SettleLease(t.Context(), lease.ID, "interrupted", awaitstore.Condition{})
			testutil.FailErr(t, "interrupt old lease", err)
			if !won {
				t.Fatal("old wait was already settled")
			}
			f.settle(old)
			f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "parent", old)
			current := f.job(id, "child-reader", "current", "parent")
			f.arm()
			f.nameUnavailable.Store(false)
			f.loop.Subscriptions.AskAgain(t.Context())
			f.checkActive()
			f.nudge(kind, current)
			if kind == "message" {
				f.checkOutcome(awaitstore.OutcomeMessage)
			} else {
				f.checkOutcome(awaitstore.OutcomeNotice)
			}
		})
	}
}

func TestNamedWaitRejectsNoticeAfterSettlement(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	f := newNamedWait(t)
	job := f.job(f.add("reader"), "child-reader", "job-reader", "parent")
	f.arm()
	f.settle(job)
	f.nudge("message", job)
	f.checkActive()
	f.loop.Cycles.OnWorkerCycleTerminal(t.Context(), "parent", job)
	f.checkOutcome(awaitstore.OutcomeSatisfied)
}

func TestNamedWaitRechecksNoticeAtCommit(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	f := newNamedWait(t)
	id := f.add("reader")
	old := f.job(id, "child-reader", "earlier", "parent")
	f.arm()
	f.afterReading = func() {
		f.settle(old)
		f.job(id, "child-reader", "current", "parent")
	}
	f.nudge("blocked", old)
	f.checkActive()
	f.nudge("blocked", "current")
	f.checkOutcome(awaitstore.OutcomeNotice)
}

func TestNamedWaitReceivesRunningWorkerNotices(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	for _, kind := range []string{"round", "blocked", "message"} {
		t.Run(kind, func(t *testing.T) {
			f := newNamedWait(t)
			id := f.job(f.add("reader"), "child-reader", "job-reader", "parent")
			peer := f.job(f.add("peer"), "child-peer", "job-peer", "parent")
			if kind != "blocked" {
				_, err := f.db.ExecContext(t.Context(), "UPDATE worker_jobs SET status='running'")
				testutil.FailErr(t, "run workers", err)
			}
			_, err := f.call("wait", "reader")
			testutil.FailErr(t, "wait for reader", err)
			f.checkActive()
			f.nudge(kind, peer)
			f.checkActive()
			f.nameUnavailable.Store(true)
			f.nudge(kind, id)
			if !f.db.Fired() {
				t.Fatal("notice bypassed the worker name lookup")
			}
			f.checkActive()
			f.nameUnavailable.Store(false)
			f.loop.Subscriptions.AskAgain(t.Context())
			want := awaitstore.OutcomeNotice
			if kind == "message" {
				want = awaitstore.OutcomeMessage
			}
			f.checkOutcome(want)
		})
	}
}

// The durable lease can be visible before the coordinator enters sleep.
func TestNamedWaitReceivesBlockedPrerequisiteBeforeSleep(t *testing.T) {
	testutil.FailErr(t, "install wake policies", anchorcatalog.InstallBundled())
	f := newNamedWait(t)
	job := f.job(f.add("reader"), "child-reader", "job-reader", "parent")
	f.arm()
	f.loop.Nudges.NudgeWorkerPrerequisiteBlocked(t.Context(), "parent", job, anchor.Envelope{})
	f.checkOutcome(awaitstore.OutcomeNotice)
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
