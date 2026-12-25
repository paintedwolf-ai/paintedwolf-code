package workertopology_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/pkg/api"
)

// unreadableAfterRelease makes the worker records unreadable once a job is out.
type unreadableAfterRelease struct {
	worker.WorkerQueue
	release func()
}

func (q unreadableAfterRelease) ReleaseAdmitted(ctx context.Context, jobID string) error {
	defer q.release()
	return q.WorkerQueue.ReleaseAdmitted(ctx, jobID)
}

// A worker that went out was dispatched, whether or not it can be read again.
func TestDispatchDoesNotDependOnALaterRead(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "dispatch.db")
	const sessionID = "coord-dispatch"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	records := workerrecords.New(sqlDB)
	queue := worker.NewSQLServices(sqlDB, 8).Queue
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	rt := workertopology.New(records, unreadableAfterRelease{WorkerQueue: queue, release: func() {
		_, err := sqlDB.ExecContext(t.Context(), "ALTER TABLE worker_rounds RENAME TO unreadable_rounds")
		testutil.FailErr(t, "make the rounds unreadable", err)
	}})
	batch, units, err := rt.CreateBatch(t.Context(), orchestration.TopologyBatch{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir()},
		[]orchestration.TopologyUnit{{WorkID: "scan", AgentType: "path-explorer", Prompt: "Scan paths"}})
	testutil.FailErr(t, "create batch", err)

	unit, err := rt.DispatchUnit(t.Context(), batch.ID, units[0].ID)
	testutil.FailErr(t, "dispatch unit", err)
	if unit.JobID == "" || unit.Status != api.LegStatusDispatched {
		t.Fatalf("dispatched unit = %+v", unit)
	}
	if _, err := rt.GetUnit(t.Context(), batch.ID, units[0].ID); err == nil || errors.Is(err, orchestration.ErrTopologyUnitNotFound) {
		t.Fatalf("unreadable unit = %v", err)
	}
	if _, err := rt.GetUnit(t.Context(), "absent", units[0].ID); !errors.Is(err, orchestration.ErrTopologyUnitNotFound) {
		t.Fatalf("absent batch = %v", err)
	}
}

// A unit that does not exist is a known answer, whoever asks for it.
func TestAnAbsentUnitIsAKnownAnswer(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "absent.db")
	const sessionID = "coord-absent"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	rt := workertopology.New(workerrecords.New(sqlDB), worker.NewSQLServices(sqlDB, 8).Queue)
	batch, _, err := rt.CreateBatch(t.Context(), orchestration.TopologyBatch{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir()},
		[]orchestration.TopologyUnit{{WorkID: "scan", AgentType: "path-explorer", Prompt: "Scan paths"}})
	testutil.FailErr(t, "create batch", err)
	for name, ask := range map[string]func() error{
		"read": func() error {
			_, err := rt.GetUnit(t.Context(), batch.ID, "absent")
			return err
		},
		"update": func() error {
			return rt.UpdateUnit(t.Context(), "change", batch.ID, orchestration.TopologyUnit{ID: "absent"})
		},
		"dispatch": func() error {
			_, err := rt.DispatchUnit(t.Context(), batch.ID, "absent")
			return err
		},
	} {
		if err := ask(); !errors.Is(err, orchestration.ErrTopologyUnitNotFound) {
			t.Errorf("%s of an absent unit = %v", name, err)
		}
	}
}

// runReader is a workflow run that can be made unreadable.
type runReader struct{ err error }

func (r *runReader) AssertRunnable(context.Context, string) error            { return nil }
func (r *runReader) AssertWorkerTask(context.Context, *api.WorkerTask) error { return r.err }

// A dispatch that could not read its workflow says that nothing was stored, so
// asking again makes one job.
func TestADispatchWithoutItsWorkflowStoresNothing(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "unread.db")
	const sessionID, runID = "coord-unread", "run-unread"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	insertWorkflowRun(t, sqlDB, runID, sessionID)
	queue := worker.NewSQLServices(sqlDB, 8).Queue
	run := &runReader{err: errors.New("run cannot be read")}
	queue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: run, Tasks: run})
	rt := workertopology.New(workerrecords.New(sqlDB), queue)
	batch, units, err := rt.CreateBatch(t.Context(), orchestration.TopologyBatch{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(), WorkflowRunID: runID},
		[]orchestration.TopologyUnit{{WorkID: "scan", AgentType: "path-explorer", Prompt: "Scan paths", Phase: "triage"}})
	testutil.FailErr(t, "create batch", err)
	jobs := func() (n int) {
		testutil.FailErr(t, "count jobs", sqlDB.QueryRowContext(t.Context(), "SELECT count(*) FROM worker_jobs").Scan(&n))
		return n
	}

	var notWritten *runstate.NotWrittenError
	if _, err := rt.DispatchUnit(t.Context(), batch.ID, units[0].ID); !errors.As(err, &notWritten) || jobs() != 0 {
		t.Fatalf("dispatch without its workflow = %v, %d jobs", err, jobs())
	}
	run.err = nil
	_, err = rt.DispatchUnit(t.Context(), batch.ID, units[0].ID)
	testutil.FailErr(t, "dispatch once the workflow can be read", err)
	if jobs() != 1 {
		t.Fatalf("jobs = %d", jobs())
	}
}

// jobReads fails or loses the read of a job.
type jobReads struct {
	worker.WorkerQueue
	err  error
	gone bool
}

func (q *jobReads) Get(jobID string) (*api.WorkerTask, bool) {
	if q.err != nil || q.gone {
		return nil, false
	}
	return q.WorkerQueue.Get(jobID)
}

func (q *jobReads) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	if q.err != nil || q.gone {
		return nil, false, q.err
	}
	return q.WorkerQueue.ReadTask(ctx, jobID)
}

// How a worker ended is what its job says. A job that cannot be read is an
// error, and one that is gone is no success, though the round has a result.
func TestAnEndedUnitIsWhatItsJobSays(t *testing.T) {
	for want, result := range map[api.LegStatus]api.WorkerResult{
		api.LegStatusFailed:   {Status: "failed", Summary: "Scan failed"},
		api.LegStatusComplete: {Status: "complete", Summary: "Scan done"},
	} {
		t.Run(string(want), func(t *testing.T) {
			sqlDB := testdbfixture.Open(t, "ended.db")
			const sessionID = "coord-ended"
			testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
			queue := worker.NewSQLServices(sqlDB, 4).Queue
			jobs := &jobReads{WorkerQueue: queue}
			rt := workertopology.New(workerrecords.New(sqlDB), jobs)
			batch, units, err := rt.CreateBatch(t.Context(), orchestration.TopologyBatch{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir()},
				[]orchestration.TopologyUnit{{WorkID: "scan", AgentType: "path-explorer", Prompt: "Scan paths"}})
			testutil.FailErr(t, "create batch", err)
			ended, err := workertopologytest.DispatchAndSettle(t.Context(), rt, queue, batch.ID, units[0].ID, result)
			testutil.FailErr(t, "settle unit", err)
			if ended.Status != want {
				t.Fatalf("unit = %+v, want %s", ended, want)
			}

			jobs.err = errors.New("job cannot be read")
			if unit, err := rt.GetUnit(t.Context(), batch.ID, units[0].ID); !errors.Is(err, jobs.err) {
				t.Fatalf("unit of an unread job = %+v, %v", unit, err)
			}
			jobs.err, jobs.gone = nil, true
			if unit, err := rt.GetUnit(t.Context(), batch.ID, units[0].ID); !errors.Is(err, orchestration.ErrTopologyUnitNotFound) {
				t.Fatalf("unit without its job = %+v, %v", unit, err)
			}
			jobs.gone = false
			again, err := rt.GetUnit(t.Context(), batch.ID, units[0].ID)
			testutil.FailErr(t, "read unit again", err)
			if again.Status != want || again.Summary != ended.Summary {
				t.Fatalf("unit read again = %+v, want %+v", again, ended)
			}
		})
	}
}

// One change of a unit is stored once however often it is asked for, and a
// worker that takes no more changes refuses it for good.
func TestAChangeOfAUnitIsMadeOnceOrRefused(t *testing.T) {
	sqlDB := testdbfixture.Open(t, "change.db")
	const sessionID = "coord-change"
	testdbseed.InsertSession(t, sqlDB, sessionID, testdbseed.DefaultProjectID)
	records := workerrecords.New(sqlDB)
	rt := workertopology.New(records, worker.NewSQLServices(sqlDB, 8).Queue)
	batch, units, err := rt.CreateBatch(t.Context(), orchestration.TopologyBatch{SessionID: sessionID, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir()},
		[]orchestration.TopologyUnit{{WorkID: "scan", AgentType: "path-explorer", Prompt: "Scan paths"}})
	testutil.FailErr(t, "create batch", err)
	changes := func() (n int) {
		testutil.FailErr(t, "count changes", sqlDB.QueryRowContext(t.Context(), "SELECT count(*) FROM worker_operations WHERE kind = 'set_charter'").Scan(&n))
		return n
	}

	change := units[0]
	change.Prompt = "Scan the changed paths"
	_, err = sqlDB.ExecContext(t.Context(), "ALTER TABLE workers RENAME TO unreadable_workers")
	testutil.FailErr(t, "make the workers unreadable", err)
	if err := rt.UpdateUnit(t.Context(), "change", batch.ID, change); err == nil || errors.Is(err, orchestration.ErrTopologyChangeRefused) {
		t.Fatalf("change of an unreadable worker = %v", err)
	}
	_, err = sqlDB.ExecContext(t.Context(), "ALTER TABLE unreadable_workers RENAME TO workers")
	testutil.FailErr(t, "make the workers readable", err)
	testutil.FailErr(t, "change the unit", rt.UpdateUnit(t.Context(), "change", batch.ID, change))
	// The answer of the change got lost, so the runtime still holds the old unit.
	restored := workertopology.New(records, worker.NewSQLServices(sqlDB, 8).Queue)
	_, _, err = restored.CreateBatch(t.Context(), *batch, units)
	testutil.FailErr(t, "hold the old unit", err)
	testutil.FailErr(t, "ask for the change again", restored.UpdateUnit(t.Context(), "change", batch.ID, change))
	if changes() != 1 {
		t.Fatalf("changes stored = %d", changes())
	}

	testutil.FailErr(t, "abort batch", rt.AbortBatch(t.Context(), batch.ID, "aborted"))
	change.Prompt = "Scan nothing"
	if err := rt.UpdateUnit(t.Context(), "late", batch.ID, change); !errors.Is(err, orchestration.ErrTopologyChangeRefused) {
		t.Fatalf("change of a closed worker = %v", err)
	}
}
