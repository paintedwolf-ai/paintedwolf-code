package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/internal/watchkind"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// refusingStore is a database that answers nothing while it refuses. It counts what it is asked.
type refusingStore struct {
	db.Handle
	refuses atomic.Bool
	asked   atomic.Int64
}

func (r *refusingStore) context(ctx context.Context) context.Context {
	r.asked.Add(1)
	if !r.refuses.Load() {
		return ctx
	}
	refused, cancel := context.WithCancel(ctx)
	cancel()
	return refused
}

func (r *refusingStore) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return r.Handle.ExecContext(r.context(ctx), query, args...)
}

func (r *refusingStore) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return r.Handle.QueryContext(r.context(ctx), query, args...)
}

func (r *refusingStore) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return r.Handle.QueryRowContext(r.context(ctx), query, args...)
}

func (r *refusingStore) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	return r.Handle.BeginTx(r.context(ctx), opts)
}

func (r *refusingStore) DataDir() string { return db.DataDir(r.Handle) }

const failingChild, failingJob = "failing-child", "failing-job"

// newFailingWatchHost is a coordinator with one worker, whose watches use the database that wrap returns.
func newFailingWatchHost(t *testing.T, wrap func(*db.Store) db.Handle) (*serveBuilder, *watch.Store, watch.Owner, string) {
	t.Helper()
	database := testdbfixture.Open(t, "watch_failures.db")
	root := t.TempDir()
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, root)
	repos := sessionstore.NewSQL(database)
	parent, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create the coordinator", err)
	testdbseed.InsertChildSession(t, database, failingChild, parent.ID)
	_, err = database.ExecContext(t.Context(), `INSERT INTO worker_jobs
		(id, project_id, parent_session_id, child_session_id, agent_type, status, prompt, brief, created_at)
		VALUES (?, ?, ?, ?, 'implementer', 'running', 'work', 'work', '2026-05-01T10:00:00Z')`,
		failingJob, testdbseed.DefaultProjectID, parent.ID, failingChild)
	testutil.FailErr(t, "insert the job", err)
	actor, records := workerrecords.Actor{SessionID: parent.ID, Role: workerrecords.RoleCoordinator, PrincipalID: parent.ID}, workerrecords.New(database)
	created, err := records.CreateWorker(t.Context(), actor, workerrecords.Op{ID: "create"}, workerrecords.WorkerSpec{
		AgentType: "implementer", ScopeMode: workerrecords.ScopeWrite, ChildSessionID: failingChild,
	})
	testutil.FailErr(t, "create the worker", err)
	_, err = records.AdmitRound(t.Context(), actor, workerrecords.Op{ID: "admit"}, created.WorkerID, workerrecords.RoundSpec{JobID: failingJob, ExecutionTarget: "local"})
	testutil.FailErr(t, "admit the worker's round", err)
	handle := wrap(database)
	ws := watch.NewStore(handle, nil, watch.ProjectRootAuthority(handle))
	rt := coordinator.NewRuntime(coordinator.RuntimeDeps{LoopWakeDeps: func() loopwake.LoopDeps {
		return loopwake.LoopDeps{
			GetSession: repos.Sessions.Get,
			ParentWorkerReading: func(context.Context, *api.Session) (workeroutcomes.ParentReading, error) {
				return workeroutcomes.ParentReading{Known: true}, nil
			},
		}
	}})
	rt.CoordinatorLoop().Waits.Subscriptions.SetWatchStore(ws)
	b := newTestWatchProducerBuilder(t, database, repos, processcontrol.New(database, repos.Sessions, nil, nil, nil), rt)
	wireWatchProducers(b, ws)
	return b, ws, watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: parent.ID}, root
}

// However often a thing happens while the store takes nothing, it is told once when the store does.
func TestWhatIsHeldDoesNotGrowWithTheFailure(t *testing.T) {
	for name, happens := range map[string]func(*testing.T, *serveBuilder, string, string){
		"a file changes": func(t *testing.T, _ *serveBuilder, _, root string) {
			repochange.Notify(t.Context(), repochange.Event{Kind: repochange.WorktreeChanged, ProjectDir: root})
		},
		"the branch moves": func(t *testing.T, _ *serveBuilder, _, root string) {
			repochange.Notify(t.Context(), repochange.Event{Kind: repochange.HeadMoved, ProjectDir: root})
		},
		"a worker asks": func(t *testing.T, b *serveBuilder, _, _ string) {
			_, err := b.sessions.Decisions.Put(t.Context(), api.WorkerDecisionRequest{
				ChildSessionID: failingChild, WorkerID: failingJob, Question: "Which one?",
			})
			testutil.FailErr(t, "ask", err)
		},
		"a worker goes on": func(t *testing.T, b *serveBuilder, parent, _ string) {
			b.sessions.Manager.Coordinator.Workers.OnWatchRunning(t.Context(), parent, failingJob, watchkind.WorkerEventState, "", "occurrence", "")
		},
		"a worker stops": func(t *testing.T, b *serveBuilder, parent, _ string) {
			b.sessions.Manager.Coordinator.Workers.OnWatchTerminal(t.Context(), parent, failingJob)
		},
	} {
		t.Run(name, func(t *testing.T) {
			askedAfter := func(times int) int64 {
				var store *refusingStore
				b, ws, owner, root := newFailingWatchHost(t, func(database *db.Store) db.Handle {
					store = &refusingStore{Handle: database}
					return store
				})
				pass := func() int64 {
					store.asked.Store(0)
					ws.AskAgain(t.Context())
					return store.asked.Load()
				}
				idle := pass()
				store.refuses.Store(true)
				for range times {
					happens(t, b, owner.SessionID, root)
				}
				store.refuses.Store(false)
				asked := pass()
				if again := pass(); again != idle {
					t.Fatalf("a second pass asked %d times, a pass with nothing held %d times", again, idle)
				}
				return asked - idle
			}
			once, often := askedAfter(1), askedAfter(25)
			if once == 0 || often != once {
				t.Fatalf("a pass asks %d times more after one failure and %d times more after 25", once, often)
			}
		})
	}
}

// parentOfOneWorker is all that the bridge asks of a coordinator. It counts the wakes.
type parentOfOneWorker struct {
	task  workeroutcomes.SummaryInput
	wakes int
}

func (p *parentOfOneWorker) TaskByID(context.Context, string) (workeroutcomes.SummaryInput, bool, error) {
	return p.task, true, nil
}

func (p *parentOfOneWorker) ProjectResult(_ context.Context, _ workeroutcomes.SummaryInput, result api.WorkerResult) (string, error) {
	return result.Status, nil
}
func (*parentOfOneWorker) ProjectFailure(context.Context, workeroutcomes.SummaryInput, error) error {
	return nil
}
func (*parentOfOneWorker) RecordTerminalProof(context.Context, string, string, string) error {
	return nil
}
func (*parentOfOneWorker) EnvelopeForTerminal(context.Context, string, string) anchor.Envelope {
	return anchor.Envelope{}
}
func (*parentOfOneWorker) ShouldNudge(context.Context, string, string, string) bool { return true }
func (*parentOfOneWorker) Arm(context.Context, string, string)                      {}
func (*parentOfOneWorker) Terminal(context.Context, string, string)                 {}
func (p *parentOfOneWorker) AfterTerminal(context.Context, string, string, anchor.Envelope) {
	p.wakes++
}

// A worker's end reaches its coordinator once, by its watch or by a wake, whichever step of the store fails.
func TestAWorkersEndIsToldOnceWhicheverStepFails(t *testing.T) {
	for _, watched := range []bool{false, true} {
		for _, fails := range []bool{false, true} {
			t.Run(fmt.Sprintf("watched=%t/the worker fails=%t", watched, fails), func(t *testing.T) {
				for nth := 0; ; nth++ {
					var faults *testdbfixture.FailOnce
					b, ws, owner, _ := newFailingWatchHost(t, func(database *db.Store) db.Handle {
						faults = &testdbfixture.FailOnce{Handle: database}
						return faults
					})
					var receipt watch.RegisterReceipt
					if watched {
						var err error
						receipt, err = ws.Register(t.Context(), watch.RegisterRequest{
							Owner: owner, Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{failingJob}}},
						})
						testutil.FailErr(t, "register the watch", err)
					}
					parent := &parentOfOneWorker{task: workeroutcomes.SummaryInput{
						JobID: failingJob, ParentSessionID: owner.SessionID, ChildSessionID: failingChild, ProjectID: owner.ProjectID,
					}}
					bridge := &worker.SessionOutcomeBridge{Workers: parent, Results: parent, State: parent, Closure: parent}
					bindWorkerOutcomeWatches(b, bridge)

					faults.ArmAny(nth)
					deliver := func() error {
						if fails {
							return bridge.OnWorkerFailed(t.Context(), failingJob, errors.New("the worker failed"))
						}
						return bridge.OnWorkerComplete(t.Context(), failingJob, api.WorkerResult{Status: "complete"})
					}
					if deliver() != nil {
						testutil.FailErr(t, "deliver the outcome again", deliver())
					}
					failed := faults.Fired()
					faults.Disarm()
					ws.AskAgain(t.Context())
					told := parent.wakes
					if watched {
						view, err := ws.Inspect(t.Context(), owner, receipt.Handle)
						testutil.FailErr(t, "inspect the watch", err)
						if view.LatestMatch != nil {
							told++
						}
					}
					if told != 1 || watched && parent.wakes != 0 {
						t.Errorf("with step %d failing the end was told %d times, %d by a wake", nth, told, parent.wakes)
					}
					if nth > 0 && !failed {
						return
					}
				}
			})
		}
	}
}
