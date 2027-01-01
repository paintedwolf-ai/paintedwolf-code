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
	"github.com/lycaon/lycaon/pkg/api"
)

// refusingStore is a database that refuses what happens in a failure and counts what a pass asks.
// Changes of folders are told to every host in the process, so what comes from elsewhere is
// answered and not counted.
type refusingStore struct {
	db.Handle
	asked atomic.Int64
}

// askedIn is the context key that names the part of the test a question belongs to.
type askedIn struct{}

const (
	inFailure = "failure"
	inPass    = "pass"
)

func (r *refusingStore) context(ctx context.Context) context.Context {
	switch ctx.Value(askedIn{}) {
	case inPass:
		r.asked.Add(1)
	case inFailure:
		refused, cancel := context.WithCancel(ctx)
		cancel()
		return refused
	}
	return ctx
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
	testdbseed.InsertWorkerRound(t, database, failingJob)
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
	for name, happens := range map[string]func(context.Context, *testing.T, *serveBuilder, string, string){
		"a file changes": func(ctx context.Context, _ *testing.T, _ *serveBuilder, _, root string) {
			repochange.Notify(ctx, repochange.Event{Kind: repochange.WorktreeChanged, ProjectDir: root})
		},
		"the branch moves": func(ctx context.Context, _ *testing.T, _ *serveBuilder, _, root string) {
			repochange.Notify(ctx, repochange.Event{Kind: repochange.HeadMoved, ProjectDir: root})
		},
		"a worker asks": func(ctx context.Context, t *testing.T, b *serveBuilder, _, _ string) {
			if _, putErr := b.sessions.Decisions.Put(ctx, api.WorkerDecisionRequest{
				ChildSessionID: failingChild, WorkerID: failingJob, Question: "Which one?",
			}); putErr != nil {
				testutil.FailErr(t, "ask", putErr)
			}
		},
		"a worker goes on": func(ctx context.Context, _ *testing.T, b *serveBuilder, parent, _ string) {
			b.sessions.Manager.Coordinator.Workers.OnWatchRunning(ctx, parent, failingJob, watchkind.WorkerEventState, "", "occurrence", "")
		},
		"a worker stops": func(ctx context.Context, _ *testing.T, b *serveBuilder, parent, _ string) {
			b.sessions.Manager.Coordinator.Workers.OnWatchTerminal(ctx, parent, failingJob)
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
					ws.AskAgain(context.WithValue(t.Context(), askedIn{}, inPass))
					return store.asked.Load()
				}
				idle := pass()
				for range times {
					happens(context.WithValue(t.Context(), askedIn{}, inFailure), t, b, owner.SessionID, root)
				}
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

// parentOfOneWorker is all that the bridge asks of a coordinator.
type parentOfOneWorker struct {
	task workeroutcomes.SummaryInput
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
func (*parentOfOneWorker) Arm(context.Context, string, string)      {}
func (*parentOfOneWorker) Terminal(context.Context, string, string) {}

// A worker's end matches the watch on it once, whichever step of the store fails.
func TestAWorkersEndMatchesItsWatchOnceWhicheverStepFails(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("the worker fails=%t", fails), func(t *testing.T) {
			for nth := 0; ; nth++ {
				var faults *testdbfixture.FailOnce
				b, ws, owner, _ := newFailingWatchHost(t, func(database *db.Store) db.Handle {
					faults = &testdbfixture.FailOnce{Handle: database}
					return faults
				})
				receipt, err := ws.Register(t.Context(), watch.RegisterRequest{
					Owner: owner, Conditions: []awaitstore.Condition{{Kind: "next_worker_done", Handles: []string{failingJob}}},
				})
				testutil.FailErr(t, "register the watch", err)
				parent := &parentOfOneWorker{task: workeroutcomes.SummaryInput{
					JobID: failingJob, ParentSessionID: owner.SessionID, ChildSessionID: failingChild, ProjectID: owner.ProjectID,
				}}
				bridge := &worker.SessionOutcomeBridge{Workers: parent, Results: parent, Closure: parent}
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
				view, err := ws.Inspect(t.Context(), owner, receipt.Handle)
				testutil.FailErr(t, "inspect the watch", err)
				if view.LatestMatch == nil || view.PendingMatches != 1 {
					t.Errorf("with step %d failing the watch has %d matches", nth, view.PendingMatches)
				}
				if nth > 0 && !failed {
					return
				}
			}
		})
	}
}
