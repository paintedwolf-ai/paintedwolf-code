package workertopology_test

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/workertopologytest"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workertopology"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	topoSession = "coord-topo-abort"
	topoRun     = "wf-topo-abort"
	abortReason = "human_abort"
)

// interceptQueue lets a test act around the queue calls of a dispatch or abort.
type interceptQueue struct {
	worker.WorkerQueue

	mu             sync.Mutex
	onAfterEnqueue func(task api.WorkerTask)
	onBeforeRel    func() error
	onBeforeCancel func(jobID string) error
	onAfterCancel  func(jobID string, won bool) error
	enqueued       []string
}

func (q *interceptQueue) set(change func(q *interceptQueue)) {
	q.mu.Lock()
	defer q.mu.Unlock()
	change(q)
}

func (q *interceptQueue) jobs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.enqueued...)
}

func (q *interceptQueue) Enqueue(ctx context.Context, task api.WorkerTask) (string, error) {
	jobID, err := q.WorkerQueue.Enqueue(ctx, task)
	if err != nil {
		return "", err
	}
	q.mu.Lock()
	q.enqueued = append(q.enqueued, jobID)
	after := q.onAfterEnqueue
	q.mu.Unlock()
	if after != nil {
		after(task)
	}
	return jobID, nil
}

func (q *interceptQueue) ReleaseAdmitted(ctx context.Context, jobID string) error {
	q.mu.Lock()
	before := q.onBeforeRel
	q.mu.Unlock()
	if before != nil {
		if err := before(); err != nil {
			return err
		}
	}
	return q.WorkerQueue.ReleaseAdmitted(ctx, jobID)
}

func (q *interceptQueue) CancelTransition(ctx context.Context, jobID string, result *api.WorkerResult, abort *workerrecords.JobAbort) (bool, error) {
	q.mu.Lock()
	before, after := q.onBeforeCancel, q.onAfterCancel
	q.mu.Unlock()
	if before != nil {
		if err := before(jobID); err != nil {
			return false, err
		}
	}
	won, err := q.WorkerQueue.CancelTransition(ctx, jobID, result, abort)
	if err != nil {
		return false, err
	}
	if after != nil {
		if err := after(jobID, won); err != nil {
			return false, err
		}
	}
	return won, nil
}

// interceptTasks lets a test act before a job is read.
type interceptTasks struct {
	worker.WorkerTasks
	onRead func() error
}

func (r *interceptTasks) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	if r.onRead != nil {
		if err := r.onRead(); err != nil {
			return nil, false, err
		}
	}
	return r.WorkerTasks.ReadTask(ctx, jobID)
}

// recordsHandle calls onBegin once, before the next transaction of the records.
type recordsHandle struct {
	db.Handle
	mu      sync.Mutex
	onBegin func()
}

func (h *recordsHandle) BeginTx(ctx context.Context, opts *sql.TxOptions) (*sql.Tx, error) {
	h.mu.Lock()
	onBegin := h.onBegin
	h.onBegin = nil
	h.mu.Unlock()
	if onBegin != nil {
		onBegin()
	}
	return h.Handle.BeginTx(ctx, opts)
}

func (h *recordsHandle) beforeNextTx(fn func()) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.onBegin = fn
}

// topoFixture is one batch on the production records and queue.
type topoFixture struct {
	t       *testing.T
	sqlDB   *db.Store
	handle  *recordsHandle
	records *workerrecords.Store
	sql     *worker.SQLQueue
	queue   *interceptQueue
	tasks   *interceptTasks
	rt      *workertopology.Runtime
	batch   *orchestration.TopologyBatch
	units   []orchestration.TopologyUnit
	actor   workerrecords.Actor
}

func newTopoFixture(t *testing.T, unitCount int) *topoFixture {
	t.Helper()
	sqlDB := testdbfixture.Open(t, "topology.db")
	testdbseed.InsertSession(t, sqlDB, topoSession, testdbseed.DefaultProjectID)
	insertWorkflowRun(t, sqlDB, topoRun, topoSession)
	handle := &recordsHandle{Handle: sqlDB}
	services := worker.NewSQLServices(sqlDB, 8)
	sqlQueue := services.Queue
	sqlQueue.SetWorkflowDomains(&worker.WorkflowDomains{Runs: allowWorkflow{}, Tasks: allowWorkflow{}})
	f := &topoFixture{
		t: t, sqlDB: sqlDB, handle: handle, records: workerrecords.New(handle), sql: sqlQueue,
		queue: &interceptQueue{WorkerQueue: sqlQueue}, tasks: &interceptTasks{WorkerTasks: services.Tasks},
		actor: workerrecords.Actor{SessionID: topoSession, Role: workerrecords.RoleCoordinator, PrincipalID: topoSession},
	}
	f.rt = workertopology.New(f.records, f.queue, f.tasks)
	planned := make([]orchestration.TopologyUnit, unitCount)
	for i := range planned {
		planned[i] = orchestration.TopologyUnit{WorkID: "probe-" + string(rune('0'+i)), AgentType: "path-explorer", Prompt: "Explore", Phase: "triage"}
	}
	var err error
	f.batch, f.units, err = f.rt.CreateBatch(t.Context(), orchestration.TopologyBatch{
		SessionID: topoSession, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(),
		WorkflowRunID: topoRun, Pattern: orchestration.TopologyPack,
	}, planned)
	testutil.FailErr(t, "CreateBatch", err)
	return f
}

func (f *topoFixture) settle(unit int, status string) {
	f.t.Helper()
	_, err := workertopologytest.DispatchAndSettle(f.t.Context(), f.rt, f.sql, f.tasks, f.batch.ID, f.units[unit].ID, api.WorkerResult{Status: status, Summary: "usable"})
	testutil.FailErr(f.t, "settle unit", err)
}

func (f *topoFixture) dispatch(unit int) <-chan error {
	done := make(chan error, 1)
	go func() {
		_, err := f.rt.DispatchUnit(f.t.Context(), f.batch.ID, f.units[unit].ID)
		done <- err
	}()
	return done
}

func (f *topoFixture) abort(ctx context.Context) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f.rt.AbortBatch(ctx, f.batch.ID, abortReason) }()
	return done
}

// restart is a host that knows the batch only through its workers.
func (f *topoFixture) restart() (*workertopology.Runtime, string) {
	f.t.Helper()
	rt := workertopology.New(f.records, f.sql, f.tasks)
	batchID, found, err := rt.BatchByWorkflowRun(f.t.Context(), topoRun)
	testutil.FailErr(f.t, "BatchByWorkflowRun", err)
	if !found {
		f.t.Fatal("a restarted host does not find the batch")
	}
	return rt, batchID
}

// closeWorker closes a unit's worker as somebody other than the abort would.
func (f *topoFixture) closeWorker(unit int) {
	f.t.Helper()
	_, err := f.records.Close(f.t.Context(), f.actor, workerrecords.Op{ID: "elsewhere:close:" + f.units[unit].ID}, f.units[unit].WorkerID, "closed elsewhere")
	testutil.FailErr(f.t, "close worker", err)
}

// cancelElsewhere cancels a job as somebody other than the abort would, in the
// words an abort might use: ownership is recorded, not read from a summary.
func (f *topoFixture) cancelElsewhere(jobID string) error {
	_, err := f.sql.CancelTransition(f.t.Context(), jobID, &api.WorkerResult{Status: "canceled", Summary: "topology:" + f.batch.ID + ":abort:" + abortReason}, nil)
	return err
}

// requireEnded checks that nothing of the batch can still run.
func (f *topoFixture) requireEnded() {
	f.t.Helper()
	for _, jobID := range f.queue.jobs() {
		if task, ok := f.tasks.Get(jobID); !ok || !task.Status.IsTerminal() {
			f.t.Errorf("job %s = %+v, want ended", jobID, task)
		}
	}
	for _, u := range f.units {
		rounds, err := f.records.Rounds(f.t.Context(), f.actor, u.WorkerID)
		testutil.FailErr(f.t, "Rounds", err)
		for _, round := range rounds {
			if round.SettledAt == "" {
				f.t.Errorf("round %+v of unit %s is not settled", round, u.WorkID)
			}
		}
	}
}

// requireOutcomesOnlyOfRounds checks that a unit which never began has nothing
// to report to its coordinator.
func (f *topoFixture) requireOutcomesOnlyOfRounds() {
	f.t.Helper()
	pending, err := f.tasks.ListPendingOutcomes(f.t.Context())
	testutil.FailErr(f.t, "pending outcomes", err)
	began := 0
	for _, u := range f.units {
		rounds, err := f.records.Rounds(f.t.Context(), f.actor, u.WorkerID)
		testutil.FailErr(f.t, "Rounds", err)
		began += len(rounds)
	}
	if len(pending) != began {
		f.t.Errorf("pending outcomes = %+v, want one for each of %d rounds", pending, began)
	}
}

// requireOutcome checks the batch on this host and on a restarted one.
func (f *topoFixture) requireOutcome(want orchestration.TopologyBatchStatus) {
	f.t.Helper()
	ctx := f.t.Context()
	restarted, restoredID := f.restart()
	for _, host := range []struct {
		name  string
		rt    *workertopology.Runtime
		batch string
	}{{"this host", f.rt, f.batch.ID}, {"a restarted host", restarted, restoredID}} {
		got, err := host.rt.GetBatch(ctx, host.batch)
		testutil.FailErr(f.t, host.name+" GetBatch", err)
		if got.Status != want {
			f.t.Errorf("%s: batch = %q, want %q", host.name, got.Status, want)
		}
		if want != orchestration.TopologyBatchAborted {
			continue
		}
		if got.Reason != abortReason {
			f.t.Errorf("%s: reason = %q, want %q", host.name, got.Reason, abortReason)
		}
	}
	if want != orchestration.TopologyBatchAborted {
		return
	}
	before := len(f.queue.jobs())
	if _, err := f.rt.DispatchUnit(ctx, f.batch.ID, f.units[len(f.units)-1].ID); !errors.Is(err, orchestration.ErrTopologyBatchAborted) {
		f.t.Errorf("dispatch after the abort = %v, want ErrTopologyBatchAborted", err)
	}
	if after := len(f.queue.jobs()); after != before {
		f.t.Errorf("dispatch after the abort enqueued %d jobs", after-before)
	}
}

// dispatchMoment stops a dispatch at one point of its way until proceed closes.
type dispatchMoment struct {
	name   string
	arrest func(f *topoFixture, proceed <-chan struct{})
	// noRound: the job is canceled before its worker has a round.
	noRound bool
	// succeeds: the dispatch is past its last look at the abort.
	succeeds bool
}

var dispatchMoments = []dispatchMoment{
	{name: "enqueued", noRound: true, arrest: func(f *topoFixture, proceed <-chan struct{}) {
		f.queue.set(func(q *interceptQueue) { q.onAfterEnqueue = func(api.WorkerTask) { <-proceed } })
	}},
	{name: "admitting its round", arrest: func(f *topoFixture, proceed <-chan struct{}) {
		f.queue.set(func(q *interceptQueue) {
			q.onAfterEnqueue = func(api.WorkerTask) { f.handle.beforeNextTx(func() { <-proceed }) }
		})
	}},
	{name: "releasing its job", succeeds: true, arrest: func(f *topoFixture, proceed <-chan struct{}) {
		f.queue.set(func(q *interceptQueue) { q.onBeforeRel = func() error { <-proceed; return nil } })
	}},
}

// Wherever a dispatch is when its batch is aborted, and whatever happens to the
// cancellation, the abort can be finished, leaves nothing running and is known
// to a restarted host. It is confirmed to nobody before that.
func TestAbortBesideADispatchLeavesNothingRunning(t *testing.T) {
	unavailable := errors.New("cancel unavailable")
	for _, moment := range dispatchMoments {
		for _, fault := range []struct {
			name      string
			elsewhere bool
			arrange   func(f *topoFixture)
		}{
			{name: "cancel works", arrange: func(*topoFixture) {}},
			{name: "cancel fails until the abort is retried", arrange: func(f *topoFixture) {
				f.queue.set(func(q *interceptQueue) { q.onBeforeCancel = func(string) error { return unavailable } })
			}},
			{name: "cancel commits and its answer is lost", arrange: func(f *topoFixture) {
				f.queue.set(func(q *interceptQueue) {
					q.onAfterCancel = func(_ string, won bool) error {
						if won {
							return unavailable
						}
						return nil
					}
				})
			}},
			{name: "somebody else cancels first", elsewhere: true, arrange: func(f *topoFixture) {
				f.queue.set(func(q *interceptQueue) { q.onBeforeCancel = f.cancelElsewhere })
			}},
		} {
			for _, siblings := range []int{0, 1} {
				name := moment.name + "/" + fault.name
				if siblings > 0 {
					name += "/beside a completed unit"
				}
				t.Run(name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						f := newTopoFixture(t, siblings+1)
						if siblings > 0 {
							f.settle(0, "complete")
						}
						fault.arrange(f)
						proceed := make(chan struct{})
						moment.arrest(f, proceed)
						dispatched := f.dispatch(siblings)
						synctest.Wait()
						aborted := f.abort(t.Context())
						synctest.Wait()
						select {
						case err := <-aborted:
							t.Fatalf("the abort ended beside an unfinished dispatch: %v", err)
						default:
						}
						close(proceed)

						dispatchErr, abortErr := <-dispatched, <-aborted
						if moment.succeeds != (dispatchErr == nil) {
							t.Errorf("dispatch = %v, want success %t", dispatchErr, moment.succeeds)
						}
						// Somebody else's cancellation leaves the abort nothing to end
						// unless the worker is still open.
						want := orchestration.TopologyBatchAborted
						if fault.elsewhere && !moment.noRound {
							want = orchestration.TopologyBatchFailed
						}
						confirmed := errors.Is(dispatchErr, orchestration.ErrTopologyBatchAborted)
						if confirmed && (abortErr != nil || want != orchestration.TopologyBatchAborted) {
							t.Errorf("dispatch reports a confirmed abort, but the abort = %v and ends %q", abortErr, want)
						}
						if abortErr != nil {
							if !errors.Is(abortErr, unavailable) {
								t.Fatalf("abort = %v, want %v", abortErr, unavailable)
							}
							got, err := f.rt.GetBatch(t.Context(), f.batch.ID)
							testutil.FailErr(t, "GetBatch", err)
							task, _ := f.tasks.Get(f.queue.jobs()[len(f.queue.jobs())-1])
							if got.Status == orchestration.TopologyBatchAborted && !task.Status.IsTerminal() {
								t.Error("the batch reads as aborted while its job can still run")
							}
							f.queue.set(func(q *interceptQueue) { q.onBeforeCancel, q.onAfterCancel = nil, nil })
							testutil.FailErr(t, "retried abort", f.rt.AbortBatch(t.Context(), f.batch.ID, abortReason))
						}
						f.requireEnded()
						f.requireOutcome(want)
					})
				})
			}
		}
	}
}

// The host can end between a cancellation and the end of its abort. Only the
// receipt then tells an aborted unit from one that somebody ended on its own.
func TestRestartedHostTellsAnAbortedUnitFromOneEndedElsewhere(t *testing.T) {
	for _, moment := range dispatchMoments {
		if moment.succeeds {
			continue
		}
		for _, elsewhere := range []bool{false, true} {
			name, want := moment.name+"/canceled by the abort", orchestration.TopologyBatchAborted
			if elsewhere {
				name, want = moment.name+"/canceled elsewhere", orchestration.TopologyBatchFailed
			}
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := newTopoFixture(t, 2)
					f.settle(0, "complete")
					if elsewhere {
						f.queue.set(func(q *interceptQueue) { q.onBeforeCancel = f.cancelElsewhere })
					}
					proceed := make(chan struct{})
					moment.arrest(f, proceed)
					dispatched := f.dispatch(1)
					synctest.Wait()
					abortCtx, endHost := context.WithCancel(t.Context())
					aborted := f.abort(abortCtx)
					synctest.Wait()
					endHost()
					if err := <-aborted; !errors.Is(err, context.Canceled) {
						t.Fatalf("abort of an ending host = %v, want context.Canceled", err)
					}
					close(proceed)
					if err := <-dispatched; err == nil || errors.Is(err, orchestration.ErrTopologyBatchAborted) {
						t.Fatalf("dispatch = %v, want an unconfirmed abort", err)
					}
					if moment.noRound {
						f.closeWorker(1)
					}

					time.Sleep(time.Hour)
					expireReceipts(t, f.sqlDB)
					restarted, batchID := f.restart()
					if _, err := restarted.DispatchUnit(t.Context(), batchID, f.units[1].ID); err == nil {
						t.Fatal("a restarted host dispatched a unit of a batch with an unfinished abort")
					}
					testutil.FailErr(t, "abort after the restart", restarted.AbortBatch(t.Context(), batchID, "retried"))
					f.requireEnded()
					f.requireOutcome(want)

					time.Sleep(time.Hour)
					expireReceipts(t, f.sqlDB)
					time.Sleep(time.Hour)
					expireReceipts(t, f.sqlDB)
					for _, u := range f.units {
						if _, found, err := f.records.AbortedBatchOfWorker(t.Context(), f.actor, u.WorkerID); err != nil || found {
							t.Errorf("finished abort of unit %s after cleanup = (%v, %v), want gone", u.WorkID, found, err)
						}
					}
				})
			})
		}
	}
}

// expireReceipts runs a cleanup that keeps receipts for a minute.
func expireReceipts(t *testing.T, sqlDB *db.Store) {
	t.Helper()
	cfg := db.DefaultRetention()
	cfg.OperationJournals = time.Minute
	_, err := db.RunMaintenancePass(t.Context(), sqlDB, cfg, true)
	testutil.FailErr(t, "expire worker receipts", err)
}

// A dispatch that fails for its own reason cancels its job and does not say
// that the batch was aborted.
func TestFailedDispatchCancelsItsJob(t *testing.T) {
	refused := errors.New("release refused")
	for name, arrange := range map[string]func(f *topoFixture){
		"the worker takes no round": func(f *topoFixture) { f.closeWorker(0) },
		"the job is not released": func(f *topoFixture) {
			f.queue.set(func(q *interceptQueue) { q.onBeforeRel = func() error { return refused } })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newTopoFixture(t, 1)
			arrange(f)
			_, err := f.rt.DispatchUnit(t.Context(), f.batch.ID, f.units[0].ID)
			if err == nil || errors.Is(err, orchestration.ErrTopologyBatchAborted) {
				t.Fatalf("dispatch = %v, want its own failure", err)
			}
			if len(f.queue.jobs()) != 1 {
				t.Fatalf("jobs = %v, want one", f.queue.jobs())
			}
			f.requireEnded()
			f.requireOutcomesOnlyOfRounds()
		})
	}
}

func TestAbortedBatchLeavesOthersAloneAndIsNotRevived(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTopoFixture(t, 1)
		ctx := t.Context()
		const otherSession = "coord-other"
		testdbseed.InsertSession(t, f.sqlDB, otherSession, testdbseed.DefaultProjectID)
		other, otherUnits, err := f.rt.CreateBatch(ctx, orchestration.TopologyBatch{
			SessionID: otherSession, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: t.TempDir(),
		}, []orchestration.TopologyUnit{{WorkID: "other", AgentType: "path-explorer", Prompt: "Other"}})
		testutil.FailErr(t, "CreateBatch other", err)

		proceed := make(chan struct{})
		f.queue.set(func(q *interceptQueue) {
			q.onAfterEnqueue = func(task api.WorkerTask) {
				if task.ParentSessionID == topoSession {
					<-proceed
				}
			}
		})
		dispatched := f.dispatch(0)
		synctest.Wait()
		_, err = workertopologytest.DispatchAndSettle(ctx, f.rt, f.sql, f.tasks, other.ID, otherUnits[0].ID, api.WorkerResult{Status: "complete", Summary: "done"})
		testutil.FailErr(t, "settle the other batch beside a held dispatch", err)
		got, err := f.rt.GetBatch(ctx, other.ID)
		testutil.FailErr(t, "GetBatch other", err)
		if got.Status != orchestration.TopologyBatchDone {
			t.Fatalf("other batch = %q, want done", got.Status)
		}
		close(proceed)
		testutil.FailErr(t, "dispatch", <-dispatched)
		testutil.FailErr(t, "abort", f.rt.AbortBatch(ctx, f.batch.ID, abortReason))

		stale := f.units[0]
		stale.Status, stale.JobID = api.LegStatusPending, ""
		testutil.FailErr(t, "stale update", f.rt.UpdateUnit(ctx, f.batch.ID, stale))
		unit, err := f.rt.GetUnit(ctx, f.batch.ID, stale.ID)
		testutil.FailErr(t, "GetUnit", err)
		if unit.Status != api.LegStatusCanceled {
			t.Fatalf("unit after a stale update = %q, want canceled", unit.Status)
		}
		f.requireOutcome(orchestration.TopologyBatchAborted)
	})
}

// A canceled unit alone would read as a failed batch, so readers wait for the
// abort that canceled it.
func TestReaderDuringAnAbortWaitsForItsOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTopoFixture(t, 2)
		f.settle(0, "complete")
		testutil.FailErr(t, "dispatch", <-f.dispatch(1))
		proceed := make(chan struct{})
		f.queue.set(func(q *interceptQueue) { q.onAfterCancel = func(string, bool) error { <-proceed; return nil } })
		aborted := f.abort(t.Context())
		synctest.Wait()
		read := make(chan orchestration.TopologyBatchStatus, 1)
		go func() {
			got, err := f.rt.GetBatch(t.Context(), f.batch.ID)
			if err != nil {
				t.Errorf("GetBatch during the abort: %v", err)
				read <- ""
				return
			}
			read <- got.Status
		}()
		synctest.Wait()
		select {
		case status := <-read:
			t.Fatalf("a reader saw %q before the abort had an outcome", status)
		default:
		}
		close(proceed)
		testutil.FailErr(t, "abort", <-aborted)
		if status := <-read; status != orchestration.TopologyBatchAborted {
			t.Fatalf("reader saw %q, want aborted", status)
		}
	})
}

func TestUnitThatEndsBeforeItsCancellationKeepsItsOwnEnding(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(f *topoFixture, jobID string) error
		want orchestration.TopologyBatchStatus
	}{
		{"completed", func(f *topoFixture, _ string) error {
			claimed, err := f.sql.ClaimNext(f.t.Context(), worker.ClaimRequest{ProjectID: testdbseed.DefaultProjectID})
			if err != nil {
				return err
			}
			_, err = f.sql.Complete(f.t.Context(), claimed, api.WorkerResult{Status: "complete", Summary: "finished"})
			return err
		}, orchestration.TopologyBatchDone},
		{"canceled elsewhere", (*topoFixture).cancelElsewhere, orchestration.TopologyBatchFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTopoFixture(t, 2)
			f.settle(0, "complete")
			testutil.FailErr(t, "dispatch", <-f.dispatch(1))
			f.queue.set(func(q *interceptQueue) { q.onBeforeCancel = func(jobID string) error { return tc.end(f, jobID) } })
			testutil.FailErr(t, "abort", f.rt.AbortBatch(t.Context(), f.batch.ID, abortReason))
			f.requireEnded()
			f.requireOutcome(tc.want)
		})
	}
}

// An abort whose intent is not recorded could not be found by a restarted host,
// so it cancels nothing.
func TestAbortCancelsNothingUntilItsIntentIsRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTopoFixture(t, 1)
		ctx := t.Context()
		proceed := make(chan struct{})
		dispatchMoments[0].arrest(f, proceed)
		dispatched := f.dispatch(0)
		synctest.Wait()

		_, err := f.sqlDB.ExecContext(ctx, `CREATE TRIGGER refuse_abort_intent BEFORE INSERT ON worker_operations
			WHEN NEW.kind = '`+db.WorkerOperationBatchAbortIntent+`' BEGIN SELECT RAISE(ABORT, 'refused'); END`)
		testutil.FailErr(t, "refuse abort intents", err)
		if err := f.rt.AbortBatch(ctx, f.batch.ID, abortReason); err == nil {
			t.Fatal("an abort succeeded without its intent")
		}
		close(proceed)
		testutil.FailErr(t, "dispatch beside an unrecorded abort", <-dispatched)
		if task, ok := f.tasks.Get(f.queue.jobs()[0]); !ok || task.Status.IsTerminal() {
			t.Fatalf("job after an unrecorded abort = %+v, want still queued", task)
		}

		_, err = f.sqlDB.ExecContext(ctx, `DROP TRIGGER refuse_abort_intent`)
		testutil.FailErr(t, "accept abort intents", err)
		testutil.FailErr(t, "retried abort", f.rt.AbortBatch(ctx, f.batch.ID, abortReason))
		f.requireEnded()
		f.requireOutcome(orchestration.TopologyBatchAborted)
	})
}
