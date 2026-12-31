package worker

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/worker/jobstate"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerplan/plantest"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	jobRead      = "FROM worker_jobs"
	claimRenewal = "-- name: RenewWorkerClaim "
)

// eachFailedRead repeats attempt with a different one of its job reads failing
// each time, until an attempt makes fewer reads than that. during reports
// whether a read of operation failed.
func eachFailedRead(t *testing.T, attempt func(t *testing.T, q *SQLQueue, during func(operation func()) bool)) {
	t.Helper()
	for nth, fired := 1, true; fired; nth++ {
		t.Run(fmt.Sprintf("read %d", nth), func(t *testing.T) {
			q, database := queueThatFailsOnce(t)
			defer func() { fired = database.Fired() }()
			attempt(t, q, func(operation func()) bool {
				database.During(jobRead, nth, operation)
				return database.Fired()
			})
		})
	}
}

func queueThatFailsOnce(t *testing.T) (*SQLQueue, *testdbfixture.FailOnce) {
	t.Helper()
	database := &testdbfixture.FailOnce{Handle: testdbfixture.Open(t, "workers.db")}
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	testdbseed.InsertSession(t, database, "child", testdbseed.DefaultProjectID)
	return newTestQueueOnDatabase(database, 1), database
}

func jobStatus(t *testing.T, q *SQLQueue, id string) api.WorkerStatus {
	t.Helper()
	task, found, err := q.reads.ReadTask(t.Context(), id)
	if err != nil || !found {
		t.Fatalf("read worker: found=%v err=%v", found, err)
	}
	return task.Status
}

type cancellationLog []string

func (l *cancellationLog) Append(_ context.Context, _ string, in workeroutcomes.CancellationInput) error {
	*l = append(*l, in.JobID)
	return nil
}

func (*cancellationLog) Terminal(context.Context, string, string) {}

// A stop that could not read its worker fails, and the same stop asked for
// again releases the runtime and leaves one record.
func TestAStopIsRefusedWhileItsWorkerCannotBeRead(t *testing.T) {
	stops := map[string]func(*CancelService, context.Context, string) (api.WorkerCancelResult, error){
		"person": func(s *CancelService, ctx context.Context, id string) (api.WorkerCancelResult, error) {
			return s.CancelJob(ctx, id, "stop")
		},
		"coordinator": func(s *CancelService, ctx context.Context, id string) (api.WorkerCancelResult, error) {
			return s.CancelForSession(ctx, "parent", id, "stop")
		},
		"workflow run": func(s *CancelService, ctx context.Context, id string) (api.WorkerCancelResult, error) {
			run := &RunStopService{Queue: s.Queue, Tasks: s.Tasks, Cancellations: s.Cancellations}
			err := run.CancelWorkersByRunID(ctx, "run", "stop")
			return api.WorkerCancelResult{Status: api.WorkerStatusCanceled}, err
		},
	}
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			eachFailedRead(t, func(t *testing.T, q *SQLQueue, during func(func()) bool) {
				id := enqueueCancellationWorker(t, q)
				testutil.FailErr(t, "bind child", q.SetChildSessionID(t.Context(), id, "child"))
				_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET workflow_run_id = 'run' WHERE id = ?`, id)
				testutil.FailErr(t, "bind run", err)
				executor := &parkedRuntimeExecutor{}
				q.SetRunningCancel(NewLocalWorkerPoller(q, q.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{}).Abort)
				var log cancellationLog
				service := &CancelService{Queue: q, Tasks: q.reads, Cancellations: &log, Events: &log}

				var got api.WorkerCancelResult
				during(func() { got, err = stop(service, t.Context(), id) })
				if err != nil {
					if !testdbfixture.IsArmedFailure(err) {
						t.Fatalf("an unreadable worker was answered with %v", err)
					}
					got, err = stop(service, t.Context(), id)
				}
				testutil.FailErr(t, "stop", err)
				if got.Status != api.WorkerStatusCanceled || jobStatus(t, q, id) != api.WorkerStatusCanceled ||
					executor.stopped != "child" || !slices.Equal(log, []string{id}) {
					t.Fatalf("stop=%+v released=%q records=%v", got, executor.stopped, log)
				}
				task, _ := q.reads.Get(id)
				if task.Result == nil || task.Result.ChangeReport == nil {
					t.Fatalf("the stopped worker has no report: %+v", task.Result)
				}
			})
		})
	}
}

// steppedExecutor runs one step in place of a worker.
type steppedExecutor struct {
	parkedRuntimeExecutor
	runs int
	step func()
}

func (e *steppedExecutor) Execute(context.Context, api.WorkerTask, WorkerRunContext) (api.WorkerResult, error) {
	e.runs++
	e.step()
	return api.WorkerResult{Status: "complete", Summary: "done"}, nil
}

// executeClaimed runs a claimed job to the end of its execution, as claimAvailable does.
func executeClaimed(t *testing.T, p *LocalWorkerPoller, task *api.WorkerTask) {
	t.Helper()
	ctx, execution := p.registerExecution(t.Context(), task)
	p.execute(ctx, task)
	p.unregisterExecution(task.ID, execution)
	close(execution.done)
}

// However a round ends, a read that fails meanwhile changes neither its outcome nor a stop.
func TestAFailedReadDoesNotChangeHowARoundEnds(t *testing.T) {
	for name, c := range map[string]struct {
		stopped, panics bool
		want            api.WorkerStatus
	}{
		"finished":             {want: api.WorkerStatusComplete},
		"stopped":              {stopped: true, want: api.WorkerStatusCanceled},
		"panicked":             {panics: true, want: api.WorkerStatusFailed},
		"stopped and panicked": {stopped: true, panics: true, want: api.WorkerStatusCanceled},
	} {
		t.Run(name, func(t *testing.T) {
			eachFailedRead(t, func(t *testing.T, q *SQLQueue, during func(func()) bool) {
				id := enqueueCancellationWorker(t, q)
				testutil.FailErr(t, "bind child", q.SetChildSessionID(t.Context(), id, "child"))
				task := claimCancellationWorker(t, q)
				executor := &steppedExecutor{step: func() {
					if c.stopped {
						_, err := q.RequestCancellation(t.Context(), id, workerrecords.NewStop(workerrecords.StopByPerson, ""))
						testutil.FailErr(t, "request stop", err)
					}
					if c.panics {
						panic("worker fault")
					}
				}}
				poller := NewLocalWorkerPoller(q, q.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
				poller.terminalRetryMin = time.Millisecond

				during(func() { executeClaimed(t, poller, task) })
				if got := jobStatus(t, q, id); got == api.WorkerStatusRunning {
					expireCancellationClaim(t, q, id)
					testutil.FailErr(t, "maintain", poller.maintain(t.Context()))
				} else if got != c.want {
					t.Fatalf("round ended as %s, want %s", got, c.want)
				}
				if got := jobStatus(t, q, id); got != c.want {
					t.Fatalf("round ended as %s, want %s", got, c.want)
				}
			})
		})
	}
}

// The renewal decides whether execution may continue. The read after a refusal only identifies the reason.
func TestClaimRenewalAndReasonAreSeparate(t *testing.T) {
	for name, c := range map[string]struct {
		arrange func(*testing.T, *SQLQueue, string)
		want    error
	}{
		"held": {arrange: func(*testing.T, *SQLQueue, string) {}},
		"stopped": {want: context.Canceled, arrange: func(t *testing.T, q *SQLQueue, id string) {
			_, err := q.RequestCancellation(t.Context(), id, workerrecords.NewStop(workerrecords.StopByPerson, ""))
			testutil.FailErr(t, "request stop", err)
		}},
		"lost": {want: ErrClaimLost, arrange: func(t *testing.T, q *SQLQueue, id string) {
			_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET claim_token = 'another' WHERE id = ?`, id)
			testutil.FailErr(t, "take the claim over", err)
		}},
	} {
		for _, statement := range []string{claimRenewal, jobRead} {
			t.Run(name+"/"+statement, func(t *testing.T) {
				q, database := queueThatFailsOnce(t)
				id := enqueueCancellationWorker(t, q)
				task := claimCancellationWorker(t, q)
				poller := NewLocalWorkerPoller(q, q.reads, &countingStartExecutor{}, DefaultWorkersConfig(), discardOutcomeRecorder{})
				ctx, _ := poller.registerExecution(t.Context(), task)
				c.arrange(t, q, id)

				database.Arm(statement, 1)
				poller.renewActiveClaims(t.Context())
				want := c.want
				if statement == claimRenewal {
					if !database.Fired() || context.Cause(ctx) != nil {
						t.Fatalf("failed renewal ended claim: %v", context.Cause(ctx))
					}
					poller.renewActiveClaims(t.Context())
				} else if database.Fired() {
					want = ErrClaimLost
				}
				if cause := context.Cause(ctx); !errors.Is(cause, want) {
					t.Fatalf("claim ended with %v want %v", cause, want)
				}
			})
		}
	}
}

// A round whose claim expired is given back or stopped only from what was read about it. Until then
// it stays as it is, and the pass says so. A pass without an error has settled the round and names it
// if it was stopped.
func TestAnExpiredClaimIsLeftWhileItsJobCannotBeRead(t *testing.T) {
	for name, c := range map[string]struct {
		stopped bool
		want    api.WorkerStatus
	}{
		"interrupted": {want: api.WorkerStatusPending},
		"stopped":     {stopped: true, want: api.WorkerStatusCanceled},
	} {
		t.Run(name, func(t *testing.T) {
			eachFailedRead(t, func(t *testing.T, q *SQLQueue, during func(func()) bool) {
				id := enqueueCancellationWorker(t, q)
				claimCancellationWorker(t, q)
				if c.stopped {
					_, err := q.RequestCancellation(t.Context(), id, workerrecords.NewStop(workerrecords.StopByPerson, ""))
					testutil.FailErr(t, "request stop", err)
				}
				expireCancellationClaim(t, q, id)

				var ended []api.WorkerTask
				var err error
				failed := during(func() { ended, err = q.RecoverExpiredClaims(t.Context()) })
				got := jobStatus(t, q, id)
				if err != nil && !failed || got != c.want && (got != api.WorkerStatusRunning || err == nil) {
					t.Fatalf("the pass left the round %s and answered %v", got, err)
				}
				if named := slices.ContainsFunc(ended, func(task api.WorkerTask) bool { return task.ID == id }); err == nil && named != c.stopped {
					t.Fatalf("the pass settled the round as %s and named %+v", got, ended)
				}
				_, err = q.RecoverExpiredClaims(t.Context())
				testutil.FailErr(t, "recover again", err)
				if got := jobStatus(t, q, id); got != c.want {
					t.Fatalf("the round is %s, want %s", got, c.want)
				}
			})
		})
	}
}

func TestARoundWhoseClaimCannotBeRenewedAtItsStartIsNotEnded(t *testing.T) {
	q, database := queueThatFailsOnce(t)
	id := enqueueCancellationWorker(t, q)
	task := claimCancellationWorker(t, q)
	executor := &steppedExecutor{step: func() {}}
	poller := NewLocalWorkerPoller(q, q.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})

	database.Arm(claimRenewal, 1)
	executeClaimed(t, poller, task)
	if got := jobStatus(t, q, id); got != api.WorkerStatusRunning || executor.runs != 0 {
		t.Fatalf("status=%s runs=%d", got, executor.runs)
	}
	expireCancellationClaim(t, q, id)
	testutil.FailErr(t, "maintain", poller.maintain(t.Context()))
	executeClaimed(t, poller, claimCancellationWorker(t, q))
	if got := jobStatus(t, q, id); got != api.WorkerStatusComplete || executor.runs != 1 {
		t.Fatalf("status=%s runs=%d", got, executor.runs)
	}
}

// A machine that sleeps past a lease, or a renewal that fails, leaves the claim
// with the execution that still runs. Only one left by an ended execution is
// given back.
func TestAnExpiredClaimStaysWithItsRunningExecution(t *testing.T) {
	q, database := queueThatFailsOnce(t)
	id := enqueueCancellationWorker(t, q)
	task := claimCancellationWorker(t, q)
	executor := &steppedExecutor{}
	poller := NewLocalWorkerPoller(q, q.reads, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
	executor.step = func() {
		for range 2 {
			expireCancellationClaim(t, q, id)
			database.Arm(claimRenewal, 1)
			testutil.FailErr(t, "maintain", poller.maintain(t.Context()))
			if !database.Fired() {
				t.Fatal("the renewal did not fail")
			}
			held, _, err := q.reads.ReadTask(t.Context(), id)
			testutil.FailErr(t, "read the running worker", err)
			if held.Status != api.WorkerStatusRunning || held.ClaimToken != task.ClaimToken {
				t.Fatalf("a running worker lost its claim: %+v", held)
			}
			if again, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "fixture"}); err == nil {
				t.Fatalf("claimed %+v beside the running worker", again)
			}
		}
	}
	executeClaimed(t, poller, task)
	if got := jobStatus(t, q, id); got != api.WorkerStatusComplete || executor.runs != 1 {
		t.Fatalf("status=%s runs=%d", got, executor.runs)
	}
}

// coordinatorView is what a coordinator learns of its workers' results.
type coordinatorView struct{ told, proved []string }

func (v *coordinatorView) Append(_ context.Context, _ string, in workeroutcomes.SummaryInput) (string, error) {
	v.told = append(v.told, in.JobID)
	return in.Status, nil
}
func (*coordinatorView) Tags(context.Context, string) ([]api.WorkerSummaryMeta, error) {
	return nil, nil
}
func (v *coordinatorView) RecordWorkerTerminalProof(_ context.Context, _, jobID, _ string) error {
	v.proved = append(v.proved, jobID)
	return nil
}
func (*coordinatorView) ScaffoldVarsForSession(context.Context, string) (map[string]any, error) {
	return nil, nil
}

// tellingPoller delivers the results of q to the coordinator whose view it returns.
func tellingPoller(q *SQLQueue) (*LocalWorkerPoller, *coordinatorView) {
	view, sink := &coordinatorView{}, &invariantMockSessions{}
	results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
		Tasks: q.reads, Summaries: view, Cancellations: &cancellationLog{}, Proofs: view, WorkflowSource: view, Digests: workeroutcomes.NewDigests(),
	})
	return NewLocalWorkerPoller(q, q.reads, &countingStartExecutor{}, DefaultWorkersConfig(),
		&SessionOutcomeBridge{Workers: sink, State: sink, Closure: sink, Results: results}), view
}

// errorEntries counts the entries at error level that name id from now on.
func errorEntries(t *testing.T, id string) func() int {
	t.Helper()
	var entries bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&entries, &slog.HandlerOptions{Level: slog.LevelError})))
	t.Cleanup(func() { slog.SetDefault(before) })
	return func() int { return strings.Count(entries.String(), "job_id="+id) }
}

// A result whose job cannot be read keeps none of the others from the
// coordinator, and is told once it can. Damage is logged once, however many
// passes find it; a store that does not answer is the pass's own error.
func TestAnUnreadResultKeepsNothingFromTheOthers(t *testing.T) {
	const unanswered = "the store does not answer"
	for _, cause := range []string{unanswered, "created_at", "started_at", "completed_at"} {
		for unread := range 2 {
			t.Run(fmt.Sprintf("%s for result %d", cause, unread), func(t *testing.T) {
				q, database := queueThatFailsOnce(t)
				var ids []string
				for range 2 {
					ids = append(ids, enqueueCancellationWorker(t, q))
					won, err := q.Complete(t.Context(), claimCancellationWorker(t, q), api.WorkerResult{Status: "complete", Summary: "done"})
					if err != nil || !won {
						t.Fatalf("complete: won=%v err=%v", won, err)
					}
				}
				poller, view := tellingPoller(q)
				entries := errorEntries(t, ids[unread])
				var err error
				pass := func() { err = poller.Outcomes.DeliverPending(t.Context()) }
				if cause == unanswered {
					database.During(jobRead, unread+1, pass)
					if !testdbfixture.IsArmedFailure(err) || entries() != 0 {
						t.Fatalf("the pass answered %v and logged %d entries", err, entries())
					}
				} else {
					var stored string
					testutil.FailErr(t, "read "+cause, q.store.db.QueryRowContext(t.Context(),
						`SELECT `+cause+` FROM worker_jobs WHERE id = ?`, ids[unread]).Scan(&stored))
					set := func(value string) {
						_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+cause+` = ? WHERE id = ?`, value, ids[unread])
						testutil.FailErr(t, "write "+cause, err)
					}
					set("damaged")
					for range 3 {
						pass()
						testutil.FailErr(t, "deliver beside a damaged result", err)
					}
					if entries() != 1 {
						t.Fatalf("three passes logged %d entries", entries())
					}
					set(stored)
				}
				if want := []string{ids[1-unread]}; !slices.Equal(view.told, want) {
					t.Fatalf("told=%v, want %v", view.told, want)
				}
				pass()
				testutil.FailErr(t, "deliver once it can be read", err)
				if want := []string{ids[1-unread], ids[unread]}; !slices.Equal(view.told, want) {
					t.Fatalf("told=%v, want %v", view.told, want)
				}
			})
		}
	}
}

// An outcome counts as delivered only after the coordinator has it.
func TestACoordinatorHearsOfARoundWhoseJobCouldNotBeRead(t *testing.T) {
	for name, settle := range map[string]func(context.Context, *SQLQueue, *api.WorkerTask) (bool, error){
		"finished": func(ctx context.Context, q *SQLQueue, task *api.WorkerTask) (bool, error) {
			return q.Complete(ctx, task, api.WorkerResult{Status: "complete", Summary: "done"})
		},
		"failed": func(ctx context.Context, q *SQLQueue, task *api.WorkerTask) (bool, error) {
			return q.Fail(ctx, task, errors.New("provider unavailable"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			eachFailedRead(t, func(t *testing.T, q *SQLQueue, during func(func()) bool) {
				id := enqueueCancellationWorker(t, q)
				won, err := settle(t.Context(), q, claimCancellationWorker(t, q))
				if err != nil || !won {
					t.Fatalf("settle: won=%v err=%v", won, err)
				}
				poller, view := tellingPoller(q)
				during(func() { poller.publishCommittedOutcome(t.Context(), id) })
				testutil.FailErr(t, "deliver pending outcomes", poller.Outcomes.DeliverPending(t.Context()))
				if !slices.Equal(view.told, []string{id}) || !slices.Equal(view.proved, []string{id}) {
					t.Fatalf("told=%v proved=%v, want %s once", view.told, view.proved, id)
				}
			})
		})
	}
}

// A next round keeps the paths of the last one, or does not start.
func TestANextRoundDoesNotStartWithoutItsPaths(t *testing.T) {
	for nth, fired := 1, true; fired; nth++ {
		t.Run(fmt.Sprintf("read %d", nth), func(t *testing.T) {
			f := newWorkerToolsFixture(t)
			f.deliver(t, "job-1")
			_, err := f.db.ExecContext(t.Context(), `UPDATE worker_jobs SET scope_json = '{"mode":"read","paths":["docs"]}' WHERE id = 'job-1'`)
			testutil.FailErr(t, "scope the first round", err)
			database := &testdbfixture.FailOnce{Handle: f.db}
			defer func() { fired = database.Fired() }()
			queue := NewSQLServices(database, 1).Queue
			f.reg = tools.NewDefaultRegistry()
			testutil.FailErr(t, "register", RegisterWorkerTools(f.reg, WorkerToolDeps{
				Ops: &workerops.Service{
					Reader:           workerops.Reader{Records: f.records, Jobs: queue.reads, Decisions: f.decisions},
					Agents:           f.ops.Agents,
					ResumeReadyWaits: f.ops.ResumeReadyWaits,
				},
				Queue: queue, Tasks: queue.reads, Plan: plantest.New(t, plantest.Deps(f.records)), ComposePrompt: testComposePrompt,
			}))

			args := map[string]any{"worker": "surveyor", "instructions": "go on"}
			database.During(jobRead, nth, func() { _, err = f.run(t, InstructWorkerTool, "call-1", args) })
			if err != nil {
				_, err = f.run(t, InstructWorkerTool, "call-1", args)
				testutil.FailErr(t, "instruct again", err)
			}
			job, ok := f.queue.reads.Get(latestJob(t, f.db))
			if !ok || job.ID == "job-1" || !slices.Equal(job.EffectiveScope().Paths, []string{"docs"}) {
				t.Fatalf("next round = %+v", job)
			}
			if n := countJobs(t, f.db); n != 2 {
				t.Fatalf("%d jobs for two rounds", n)
			}
		})
	}
}

// A terminal job that cannot be read is not delivered or ticked off; after
// repair, its real outcome is delivered.
func TestAnUnreadableOutcomeIsNotTickedOffUntilRepaired(t *testing.T) {
	cases := []struct {
		column   string
		damaged  string
		repaired string
	}{
		{column: "merge_status", damaged: `bogus`, repaired: `aborted`},
		{column: "started_at", damaged: `not-a-time`, repaired: `2026-06-01T12:00:00Z`},
	}
	for _, tc := range cases {
		t.Run(tc.column, func(t *testing.T) {
			q, _ := queueThatFailsOnce(t)
			id := enqueueCancellationWorker(t, q)
			won, err := q.Complete(t.Context(), claimCancellationWorker(t, q), api.WorkerResult{Status: "complete", Summary: "real result"})
			if err != nil || !won {
				t.Fatalf("complete: won=%v err=%v", won, err)
			}
			_, err = q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+tc.column+` = ? WHERE id = ?`, tc.damaged, id)
			testutil.FailErr(t, "damage "+tc.column, err)

			// Direct read reports db.ErrDamaged.
			if _, _, readErr := q.reads.ReadTask(t.Context(), id); !errors.Is(readErr, db.ErrDamaged) {
				t.Fatalf("ReadTask(%s) err=%v, want db.ErrDamaged", tc.column, readErr)
			}

			poller, view := tellingPoller(q)
			entries := errorEntries(t, id)
			for range 3 {
				testutil.FailErr(t, "deliver while damaged", poller.Outcomes.DeliverPending(t.Context()))
			}
			if len(view.told) != 0 {
				t.Fatalf("damaged %s was delivered: %v", tc.column, view.told)
			}
			if entries() != 1 {
				t.Fatalf("three passes logged %d entries, want 1", entries())
			}
			var delivered int
			testutil.FailErr(t, "count deliveries", q.store.db.QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM worker_outcome_deliveries WHERE worker_job_id = ?`, id).Scan(&delivered))
			if delivered != 0 {
				t.Fatalf("damaged %s was ticked off (%d deliveries)", tc.column, delivered)
			}

			// Repair and run another pass: outcome is delivered and ticked off.
			_, err = q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+tc.column+` = ? WHERE id = ?`, tc.repaired, id)
			testutil.FailErr(t, "repair "+tc.column, err)
			testutil.FailErr(t, "deliver after repair", poller.Outcomes.DeliverPending(t.Context()))
			if !slices.Equal(view.told, []string{id}) {
				t.Fatalf("after repair told=%v, want [%s]", view.told, id)
			}
			testutil.FailErr(t, "count deliveries after repair", q.store.db.QueryRowContext(t.Context(),
				`SELECT COUNT(*) FROM worker_outcome_deliveries WHERE worker_job_id = ?`, id).Scan(&delivered))
			if delivered != 1 {
				t.Fatalf("after repair deliveries=%d, want 1", delivered)
			}
		})
	}
	for _, timeCol := range []string{"created_at", "started_at", "heartbeat_at", "lease_expires_at", "completed_at"} {
		t.Run(timeCol, func(t *testing.T) {
			q, _ := queueThatFailsOnce(t)
			id := enqueueCancellationWorker(t, q)
			_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+timeCol+` = 'not-a-time' WHERE id = ?`, id)
			testutil.FailErr(t, "damage "+timeCol, err)
			if _, _, readErr := q.reads.ReadTask(t.Context(), id); !errors.Is(readErr, db.ErrDamaged) {
				t.Fatalf("ReadTask(%s) err=%v, want db.ErrDamaged", timeCol, readErr)
			}
		})
	}
}

// When the entire first page of pending outcomes is unreadable, pagination
// still reaches and delivers later pages, and a later pass starting from the
// front delivers the first page once repaired.
func TestPendingOutcomesPaginatePastUnreadableFirstPage(t *testing.T) {
	q, database := queueThatFailsOnce(t)
	q.store.outcomePageLimit = 2
	var ids []string
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for i := range 5 {
		id := enqueueCancellationWorker(t, q)
		won, err := q.Complete(t.Context(), claimCancellationWorker(t, q), api.WorkerResult{Status: "complete", Summary: fmt.Sprintf("done-%d", i)})
		if err != nil || !won {
			t.Fatalf("complete %d: won=%v err=%v", i, won, err)
		}
		stamp := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		_, err = q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = ?, completed_at = ? WHERE id = ?`, stamp, stamp, id)
		testutil.FailErr(t, "order job", err)
		ids = append(ids, id)
	}
	// Damage the entire first page (ids[0], ids[1]).
	for _, id := range ids[:2] {
		_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET result_json = '[]' WHERE id = ?`, id)
		testutil.FailErr(t, "damage first page", err)
	}

	poller, view := tellingPoller(q)
	// Limit the fault to page queries and job lookups. Hydration reads
	// through the database handle and does not count towards this boundary.
	pages := &testdbfixture.FailOnce{Handle: database}
	q.store.queries = db.New(pages)
	pages.ArmAny(1 + q.store.outcomePageLimit + 1)
	pageErr := poller.Outcomes.DeliverPending(t.Context())
	if !testdbfixture.IsArmedFailure(pageErr) || len(view.told) != 0 {
		t.Fatalf("page after damaged jobs: error=%v delivered=%v", pageErr, view.told)
	}
	testutil.FailErr(t, "pass 1 across pages", poller.Outcomes.DeliverPending(t.Context()))
	if !slices.Equal(view.told, ids[2:]) {
		t.Fatalf("pass 1 told=%v, want later pages %v", view.told, ids[2:])
	}

	// Pass 2 while first page is still damaged: nothing more delivered.
	testutil.FailErr(t, "pass 2 while damaged", poller.Outcomes.DeliverPending(t.Context()))
	if !slices.Equal(view.told, ids[2:]) {
		t.Fatalf("pass 2 told=%v, want unchanged %v", view.told, ids[2:])
	}

	// Repair first page and run pass 3: starts at the front and delivers them.
	for i, id := range ids[:2] {
		_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET result_json = ? WHERE id = ?`,
			fmt.Sprintf(`{"status":"complete","summary":"repaired-%d"}`, i), id)
		testutil.FailErr(t, "repair first page", err)
	}
	testutil.FailErr(t, "pass 3 after repair", poller.Outcomes.DeliverPending(t.Context()))
	wantAll := append(slices.Clone(ids[2:]), ids[:2]...)
	if !slices.Equal(view.told, wantAll) {
		t.Fatalf("pass 3 told=%v, want %v", view.told, wantAll)
	}
}

// A damaged pending job is left out and named so healthy pending jobs in other
// chats still start; after repair the first job is claimed too.
func TestClaimNextSkipsDamagedPendingJobAndClaimsAfterRepair(t *testing.T) {
	type damageCase struct {
		name   string
		damage func(t *testing.T, q *SQLQueue, jobID string) (repair func())
	}
	updateCol := func(col, bad string) func(*testing.T, *SQLQueue, string) func() {
		return func(t *testing.T, q *SQLQueue, jobID string) func() {
			t.Helper()
			var prev any
			testutil.FailErr(t, "read "+col, q.store.db.QueryRowContext(t.Context(), `SELECT `+col+` FROM worker_jobs WHERE id = ?`, jobID).Scan(&prev))
			write := func(val any) {
				_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET `+col+` = ? WHERE id = ?`, val, jobID)
				testutil.FailErr(t, "write "+col, err)
			}
			write(bad)
			return func() { write(prev) }
		}
	}
	cases := []damageCase{
		{name: "files_json", damage: updateCol("files_json", `{}`)},
		{name: "scope_json", damage: updateCol("scope_json", `[]`)},
		{name: "result_json", damage: updateCol("result_json", `[]`)},
		{name: "created_at", damage: updateCol("created_at", `0000-not-a-time`)},
		{name: "started_at", damage: updateCol("started_at", `not-a-time`)},
		{name: "completed_at", damage: updateCol("completed_at", `not-a-time`)},
		{
			name: "review_subject_json",
			damage: func(t *testing.T, q *SQLQueue, jobID string) func() {
				t.Helper()
				insertChildSession(t, q.store.db, "parent-1", "child-rev")
				records := workerrecords.New(q.store.db)
				coord := workerrecords.Actor{SessionID: "parent-1", Role: workerrecords.RoleCoordinator, PrincipalID: "parent-1"}
				rec, err := records.CreateWorker(t.Context(), coord, workerrecords.Op{ID: "create-rev"}, workerrecords.WorkerSpec{
					Name: "rev-worker", AgentType: "implementer", ScopeMode: workerrecords.ScopeRead, ChildSessionID: "child-rev",
				})
				testutil.FailErr(t, "create review worker", err)
				_, err = records.AdmitRound(t.Context(), coord, workerrecords.Op{ID: "round-rev"}, rec.WorkerID, workerrecords.RoundSpec{
					JobID: jobID, ExecutionTarget: string(api.ExecutionTargetLocal), Instruction: "review",
				})
				testutil.FailErr(t, "start review round", err)
				_, err = q.store.db.ExecContext(t.Context(), `UPDATE worker_rounds SET review_subject_json = '[]' WHERE job_id = ?`, jobID)
				testutil.FailErr(t, "damage review_subject_json", err)
				return func() {
					_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_rounds SET review_subject_json = '' WHERE job_id = ?`, jobID)
					testutil.FailErr(t, "repair review_subject_json", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			database := testdbfixture.Open(t, "claim_damaged_"+tc.name+".db")
			testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
			testdbseed.InsertSession(t, database, "parent-2", testdbseed.DefaultProjectID)
			q := NewSQLServices(database, 4).Queue
			job1, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Prompt: "first", Brief: "First", ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue job1", err)
			job2, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "parent-2", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Prompt: "second", Brief: "Second", ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue job2", err)
			base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
			_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = ? WHERE id = ?`, base.Format(time.RFC3339Nano), job1)
			testutil.FailErr(t, "order job1", err)
			_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = ? WHERE id = ?`, base.Add(time.Second).Format(time.RFC3339Nano), job2)
			testutil.FailErr(t, "order job2", err)

			repair := tc.damage(t, q, job1)
			entries := errorEntries(t, job1)

			// Pass 1: job1 is skipped and job2 in another chat starts.
			claimed, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim healthy job2", err)
			if claimed.ID != job2 {
				t.Fatalf("claimed=%s, want job2=%s", claimed.ID, job2)
			}
			var status1 string
			var attempt1 int
			testutil.FailErr(t, "read job1 state", database.QueryRowContext(t.Context(), `SELECT status, attempt FROM worker_jobs WHERE id = ?`, job1).Scan(&status1, &attempt1))
			if status1 != string(api.WorkerStatusPending) || attempt1 != 0 {
				t.Fatalf("damaged job1 status=%q attempt=%d, want pending/0", status1, attempt1)
			}

			// Pass 2: only damaged job1 remains, and it is logged once.
			if _, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}); !errors.Is(err, jobstate.ErrUnreadableAssignment) {
				t.Fatalf("pass 2 err=%v, want ErrUnreadableAssignment", err)
			}
			if entries() != 1 {
				t.Fatalf("two passes logged %d entries, want 1", entries())
			}

			// Repair job1 and run pass 3: job1 now starts.
			repair()
			claimed, err = q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim repaired job1", err)
			if claimed.ID != job1 {
				t.Fatalf("after repair claimed=%s, want job1=%s", claimed.ID, job1)
			}
		})
	}
}

// ListSessionPage leaves out a damaged job and names it while still returning
// the readable jobs on the page; after repair the job appears again.
func TestListSessionPageSkipsDamagedJobAndReturnsOthers(t *testing.T) {
	database := testdbfixture.Open(t, "session_page_damaged.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	q := NewSQLServices(database, 4).Queue
	job1, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "one", Brief: "One", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue job1", err)
	job2, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "two", Brief: "Two", ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue job2", err)

	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'bogus' WHERE id = ?`, job1)
	testutil.FailErr(t, "damage job1", err)

	entries := errorEntries(t, job1)
	query := SessionPageQuery{ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Limit: 10}
	for range 2 {
		page, err := q.reads.ListSessionPage(t.Context(), query)
		testutil.FailErr(t, "list session page while damaged", err)
		if len(page.Workers) != 1 || page.Workers[0].ID != job2 {
			t.Fatalf("page workers=%+v, want only %s", page.Workers, job2)
		}
	}
	if entries() != 1 {
		t.Fatalf("two page reads logged %d entries, want 1", entries())
	}

	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = NULL WHERE id = ?`, job1)
	testutil.FailErr(t, "repair job1", err)
	page, err := q.reads.ListSessionPage(t.Context(), query)
	testutil.FailErr(t, "list session page after repair", err)
	if len(page.Workers) != 2 {
		t.Fatalf("after repair page len=%d, want 2", len(page.Workers))
	}

	t.Run("consecutive_damaged_ahead_of_healthy", func(t *testing.T) {
		db2 := testdbfixture.Open(t, "session_page_consec_damaged.db")
		testdbseed.InsertSession(t, db2, "parent-1", testdbseed.DefaultProjectID)
		q2 := NewSQLServices(db2, 4).Queue
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		var ids []string
		for i := range 3 {
			id, err := q2.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Prompt: fmt.Sprintf("p%d", i), Brief: fmt.Sprintf("B%d", i),
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue", err)
			_, err = db2.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = ? WHERE id = ?`, base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano), id)
			testutil.FailErr(t, "order", err)
			ids = append(ids, id)
		}
		// Damage Limit+1 (2) consecutive leading rows with Limit=1.
		for _, id := range ids[:2] {
			_, err := db2.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'bogus' WHERE id = ?`, id)
			testutil.FailErr(t, "damage leading row", err)
		}
		page, err := q2.reads.ListSessionPage(t.Context(), SessionPageQuery{
			ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Limit: 1,
		})
		testutil.FailErr(t, "list past consecutive damaged rows", err)
		if len(page.Workers) != 1 || page.Workers[0].ID != ids[2] || page.NextCursor != "" {
			t.Fatalf("page=%+v, want only %s with empty cursor", page, ids[2])
		}
	})

	t.Run("damaged_lookahead_emits_no_cursor", func(t *testing.T) {
		db3 := testdbfixture.Open(t, "session_page_damaged_lookahead.db")
		testdbseed.InsertSession(t, db3, "parent-1", testdbseed.DefaultProjectID)
		q3 := NewSQLServices(db3, 4).Queue
		base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		var ids []string
		for i := range 3 {
			id, err := q3.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Prompt: fmt.Sprintf("p%d", i), Brief: fmt.Sprintf("B%d", i),
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue", err)
			_, err = db3.ExecContext(t.Context(), `UPDATE worker_jobs SET created_at = ? WHERE id = ?`, base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano), id)
			testutil.FailErr(t, "order", err)
			ids = append(ids, id)
		}
		// Damage the +1 lookahead row (ids[2]) with Limit=2.
		_, err := db3.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'bogus' WHERE id = ?`, ids[2])
		testutil.FailErr(t, "damage lookahead row", err)
		page, err := q3.reads.ListSessionPage(t.Context(), SessionPageQuery{
			ProjectID: testdbseed.DefaultProjectID, SessionID: "parent-1", Limit: 2,
		})
		testutil.FailErr(t, "list with damaged lookahead", err)
		if len(page.Workers) != 2 || page.Workers[0].ID != ids[0] || page.Workers[1].ID != ids[1] || page.NextCursor != "" {
			t.Fatalf("page=%+v, want [%s %s] with empty NextCursor", page, ids[0], ids[1])
		}
	})
}

// A producer with damaged result_json is not reported as rejected; it is named
// as damaged instead.
func TestDamagedProducerResultEmitsNoRejectionNotice(t *testing.T) {
	database := testdbfixture.Open(t, "blocked_damaged_result.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	q := NewSQLServices(database, 4).Queue
	producerID, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "produce", Brief: "Produce",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue producer", err)
	claimed, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
	testutil.FailErr(t, "claim producer", err)
	won, err := q.Complete(t.Context(), claimed, api.WorkerResult{Status: "complete", Summary: "done"})
	if err != nil || !won {
		t.Fatalf("complete producer: won=%v err=%v", won, err)
	}
	_, err = q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "consume", Brief: "Consume",
		ExecutionTarget: api.ExecutionTargetLocal, AfterWorkers: []string{producerID},
	})
	testutil.FailErr(t, "enqueue consumer", err)

	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET result_json = '[]' WHERE id = ?`, producerID)
	testutil.FailErr(t, "damage producer result_json", err)

	queries := db.New(database)
	var notices []string
	checker := &BlockedPrerequisites{
		List: queries.WorkerPrerequisiteStates,
		Notify: func(_ context.Context, _, consumerID, producerID, reason string) {
			notices = append(notices, consumerID+":"+producerID+":"+reason)
		},
	}
	entries := errorEntries(t, producerID)
	checker.Check(t.Context())
	checker.Check(t.Context())
	if len(notices) != 0 {
		t.Fatalf("damaged producer emitted rejection notices: %v", notices)
	}
	if entries() != 1 {
		t.Fatalf("two checks logged %d entries for damaged producer, want 1", entries())
	}
}

func TestOnlyKnownHeldQuestionsAreDelivered(t *testing.T) {
	for _, raw := range []string{"null", `{"status":42}`, `[]`} {
		t.Run(raw, func(t *testing.T) {
			ctx := t.Context()
			q := newTestQueue(t, 4, testdbseed.DefaultProjectID, "parent")
			id := enqueueCancellationWorker(t, q)
			healthy := enqueueCancellationWorker(t, q)
			_, err := q.store.db.ExecContext(ctx, `UPDATE worker_jobs SET status='held', result_json = CASE WHEN id=? THEN ? ELSE '{"status":"needs_decision"}' END`, id, raw)
			testutil.FailErr(t, "hold both jobs", err)
			poller, view := tellingPoller(q)
			entries := errorEntries(t, id)
			read := func() ([]api.WorkerTask, error) {
				return q.reads.ListPendingOutcomesForParent(ctx, testdbseed.DefaultProjectID, "parent")
			}
			listed, err := read()
			if len(listed) != 1 || listed[0].ID != healthy || (raw != "null" && !db.IsDamaged(err)) || (raw == "null" && err != nil) {
				t.Errorf("parent list = %+v, %v", listed, err)
			}
			for range 2 {
				testutil.FailErr(t, "deliver known question", poller.Outcomes.DeliverPending(ctx))
			}
			if raw != "null" && entries() != 1 {
				t.Fatalf("logged %d times for the same damage", entries())
			}
			if !slices.Equal(view.told, []string{healthy}) {
				t.Fatalf("delivered before repair = %v", view.told)
			}
			_, err = q.store.db.ExecContext(ctx, `UPDATE worker_jobs SET result_json = '{"status":"needs_decision"}' WHERE id = ?`, id)
			testutil.FailErr(t, "restore question", err)
			listed, err = read()
			testutil.FailErr(t, "read after repair", err)
			if len(listed) != 1 || listed[0].ID != id {
				t.Fatalf("parent after repair = %+v", listed)
			}
			for range 2 {
				testutil.FailErr(t, "deliver repaired question", poller.Outcomes.DeliverPending(ctx))
			}
			if !slices.Equal(view.told, []string{healthy, id}) {
				t.Fatalf("delivered after repair = %v", view.told)
			}
		})
	}
}

func TestALandingThatCannotBeReadIsNotSettled(t *testing.T) {
	eachFailedRead(t, func(t *testing.T, q *SQLQueue, during func(func()) bool) {
		id := enqueueCancellationWorker(t, q)
		_, err := q.store.db.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'applying' WHERE id = ?`, id)
		testutil.FailErr(t, "start a landing", err)
		state := workerlane.NewM14State(q.reads)
		var unsettled bool
		during(func() { unsettled, err = state.PromotionUnsettled(t.Context(), id) })
		if err == nil && !unsettled {
			t.Fatal("a landing in progress was reported as settled")
		}
		if unsettled, err := state.PromotionUnsettled(t.Context(), id); err != nil || !unsettled {
			t.Fatalf("unsettled=%v err=%v", unsettled, err)
		}
	})
}

// DamagedError wraps db.ErrDamaged and carries the readable part of the job so
// ReadableTask can project identity and state without guessing damaged fields.
func TestDamagedJobReturnsDamagedErrorWithReadableTask(t *testing.T) {
	database := testdbfixture.Open(t, "damaged_job_readable_task.db")
	testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
	q := NewSQLServices(database, 4).Queue
	id, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
		ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
		AgentType: "implementer", Prompt: "work", Brief: "Work",
		ExecutionTarget: api.ExecutionTargetLocal,
	})
	testutil.FailErr(t, "enqueue", err)
	_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'bogus', created_at = 'not-a-time' WHERE id = ?`, id)
	testutil.FailErr(t, "damage merge status", err)

	task, found, readErr := q.reads.ReadTask(t.Context(), id)
	if !db.IsDamaged(readErr) {
		t.Fatalf("ReadTask err = %v, want db.ErrDamaged", readErr)
	}
	var damagedErr *jobstate.DamagedError
	if !errors.As(readErr, &damagedErr) {
		t.Fatalf("ReadTask err = %T (%v), want *jobstate.DamagedError", readErr, readErr)
	}
	if task != nil || found {
		t.Fatalf("ReadTask returned task=%v found=%v alongside error", task, found)
	}
	readable, isDamaged, err := jobstate.ReadableTask(task, readErr)
	if err != nil || !isDamaged || readable == nil {
		t.Fatalf("ReadableTask = (%v, %v, %v), want (non-nil, true, nil)", readable, isDamaged, err)
	}
	if readable.ID != id || readable.ParentSessionID != "parent-1" || readable.Status != api.WorkerStatusPending || readable.MergeStatus != "" ||
		readable.WorkspaceKind != api.WorkerWorkspaceKindUnreadable || readable.Failure == nil {
		t.Fatalf("readable task = %+v", readable)
	}
	otherErr := errors.New("database locked")
	if got, gotDamaged, gotErr := jobstate.ReadableTask(nil, otherErr); got != nil || gotDamaged || !errors.Is(gotErr, otherErr) {
		t.Fatalf("ReadableTask(non-damage) = (%v, %v, %v), want (nil, false, %v)", got, gotDamaged, gotErr, otherErr)
	}
}

// When producer A's scope, result, or merge status cannot be read, dependent B
// stays readable and listable with A marked unreadable, and cannot start until A is repaired.
func TestDamagedPrerequisiteKeepsDependentReadableAndBlocksStart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		damageSQL string
		repairSQL string
		write     bool
	}{
		{
			name:      "scope_invalid_json",
			damageSQL: `UPDATE worker_jobs SET scope_json = '{not-json' WHERE id = ?`,
			repairSQL: `UPDATE worker_jobs SET scope_json = '{"mode":"read"}' WHERE id = ?`,
		},
		{
			name:      "write_scope_invalid_json",
			damageSQL: `UPDATE worker_jobs SET scope_json = '{not-json', merge_status = 'pending' WHERE id = ?`,
			repairSQL: `UPDATE worker_jobs SET scope_json = '{"mode":"write","paths":["a.go"]}' WHERE id = ?`,
			write:     true,
		},
		{
			name:      "write_scope_wrong_shape",
			damageSQL: `UPDATE worker_jobs SET scope_json = '[]', merge_status = 'pending' WHERE id = ?`,
			repairSQL: `UPDATE worker_jobs SET scope_json = '{"mode":"write","paths":["a.go"]}' WHERE id = ?`,
			write:     true,
		},
		{
			name:      "scope_unknown_mode",
			damageSQL: `UPDATE worker_jobs SET scope_json = '{"mode":"bogus"}' WHERE id = ?`,
			repairSQL: `UPDATE worker_jobs SET scope_json = '{"mode":"read"}' WHERE id = ?`,
		},
		{
			name:      "result_invalid_json",
			damageSQL: `UPDATE worker_jobs SET result_json = '{not-json' WHERE id = ?`,
			repairSQL: `UPDATE worker_jobs SET result_json = '{"status":"complete","summary":"repaired"}' WHERE id = ?`,
		},
		{
			name:      "merge_status_invalid",
			damageSQL: `UPDATE worker_jobs SET merge_status = 'bogus' WHERE id = ?`,
			repairSQL: `UPDATE worker_jobs SET merge_status = NULL WHERE id = ?`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database := testdbfixture.Open(t, "dep_unreadable_"+tc.name+".db")
			testdbseed.InsertSession(t, database, "parent-1", testdbseed.DefaultProjectID)
			q := NewSQLServices(database, 4).Queue

			var scope *api.TaskScope
			root := t.TempDir()
			if tc.write {
				testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, root)
				scope = &api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"a.go"}}
			}
			producerID, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Prompt: "produce", Brief: "Produce", Scope: scope, WorkspacePath: root,
				ExecutionTarget: api.ExecutionTargetLocal,
			})
			testutil.FailErr(t, "enqueue producer", err)
			claimedA, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "claim producer", err)
			won, err := q.Complete(t.Context(), claimedA, api.WorkerResult{Status: "complete", Summary: "done"})
			if err != nil || !won {
				t.Fatalf("complete producer: won=%v err=%v", won, err)
			}

			depID, err := q.EnqueueWithProjectID(t.Context(), testdbseed.DefaultProjectID, api.WorkerTask{
				ParentSessionID: "parent-1", ProjectID: testdbseed.DefaultProjectID,
				AgentType: "implementer", Prompt: "consume", Brief: "Consume", WorkspacePath: root,
				ExecutionTarget: api.ExecutionTargetLocal, AfterWorkers: []string{producerID},
			})
			testutil.FailErr(t, "enqueue dependent", err)

			tx, err := database.BeginTx(t.Context(), nil)
			testutil.FailErr(t, "begin damage", err)
			_, err = tx.ExecContext(t.Context(), `PRAGMA ignore_check_constraints = ON`)
			testutil.FailErr(t, "disable checks", err)
			_, err = tx.ExecContext(t.Context(), tc.damageSQL, producerID)
			testutil.FailErr(t, "damage producer", err)
			_, err = tx.ExecContext(t.Context(), `PRAGMA ignore_check_constraints = OFF`)
			testutil.FailErr(t, "re-enable checks", err)
			testutil.FailErr(t, "commit damage", tx.Commit())

			depTask, found, err := q.reads.ReadTask(t.Context(), depID)
			testutil.FailErr(t, "ReadTask(B) while A damaged", err)
			if !found || depTask == nil {
				t.Fatal("dependent B not found")
			}
			if len(depTask.Dependencies) != 1 || depTask.Dependencies[0].WorkerID != producerID || depTask.Dependencies[0].State != api.WorkerDependencyStateUnreadable {
				t.Fatalf("B.Dependencies = %+v, want [{WorkerID:%s State:unreadable}]", depTask.Dependencies, producerID)
			}
			listed, err := q.reads.ListBySession(t.Context(), testdbseed.DefaultProjectID, "parent-1", api.WorkerStatusPending)
			testutil.FailErr(t, "ListBySession(pending) while A damaged", err)
			if len(listed) != 1 || listed[0].ID != depID {
				t.Fatalf("ListBySession(pending) = %+v, want [%s]", listed, depID)
			}

			if got, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}); !errors.Is(err, jobstate.ErrUnreadableAssignment) {
				t.Fatalf("ClaimNext while A damaged = (%+v, %v), want ErrUnreadableAssignment", got, err)
			}

			_, err = database.ExecContext(t.Context(), tc.repairSQL, producerID)
			testutil.FailErr(t, "repair producer", err)
			if tc.write {
				if got, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal}); !errors.Is(err, ErrNoPendingJobs) {
					t.Fatalf("claim with unlanded changes = %+v, %v", got, err)
				}
				_, err = database.ExecContext(t.Context(), `UPDATE worker_jobs SET merge_status = 'merged' WHERE id = ?`, producerID)
				testutil.FailErr(t, "land repaired output", err)
			}
			depTask, _, err = q.reads.ReadTask(t.Context(), depID)
			testutil.FailErr(t, "ReadTask(B) after A repaired", err)
			if !api.PrerequisitesReady(depTask) {
				t.Fatalf("not ready after repair: %+v", depTask.Dependencies)
			}
			claimedB, err := q.ClaimNext(t.Context(), ClaimRequest{ClaimedBy: "test", ExecutionTarget: api.ExecutionTargetLocal})
			testutil.FailErr(t, "ClaimNext(B) after A repaired", err)
			if claimedB == nil || claimedB.ID != depID {
				t.Fatalf("claimed = %+v, want %s", claimedB, depID)
			}
		})
	}
}

type interruptedJobReads struct {
	db.Handle
	blocked atomic.Bool
}

func (d *interruptedJobReads) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if d.blocked.Load() && strings.Contains(query, jobRead) {
		unavailable, cancel := context.WithCancel(ctx)
		cancel()
		return d.Handle.QueryRowContext(unavailable, query, args...)
	}
	return d.Handle.QueryRowContext(ctx, query, args...)
}

func TestRenewalStopsExecutionBeforeJobReadsRecover(t *testing.T) {
	ctx := t.Context()
	database := &interruptedJobReads{Handle: testdbfixture.Open(t, "blocked.db")}
	testdbseed.InsertSession(t, database, "parent", testdbseed.DefaultProjectID)
	q := newTestQueueOnDatabase(database, 1)
	id := enqueueCancellationWorker(t, q)
	task := claimCancellationWorker(t, q)
	var p *LocalWorkerPoller
	var run context.Context
	var execution *pollerExecution
	var cause error
	p = NewLocalWorkerPoller(q, q.reads, scriptedExecutor{run: func() (api.WorkerResult, error) {
		stopped, err := q.RequestCancellation(ctx, id, workerrecords.NewStop(workerrecords.StopByHost, ""))
		if err != nil || !stopped {
			t.Fatalf("stop=%t error=%v", stopped, err)
		}
		database.blocked.Store(true)
		p.renewActiveClaims(ctx)
		cause = context.Cause(run)
		return api.WorkerResult{}, context.Canceled
	}}, DefaultWorkersConfig(), discardOutcomeRecorder{})
	run, execution = p.registerExecution(ctx, task)
	p.execute(run, task)
	p.unregisterExecution(id, execution)
	close(execution.done)
	if _, _, err := q.reads.ReadTask(ctx, id); err == nil || !errors.Is(cause, ErrClaimLost) {
		t.Fatalf("read error=%v stopped with %v", err, cause)
	}
	database.blocked.Store(false)
	if got := jobStatus(t, q, id); got != api.WorkerStatusRunning {
		t.Fatalf("lost owner settled %s", got)
	}
	expireCancellationClaim(t, q, id)
	for _, want := range []int{1, 0} {
		jobs, err := q.RecoverExpiredClaims(ctx)
		testutil.FailErr(t, "recover", err)
		if len(jobs) != want || jobStatus(t, q, id) != api.WorkerStatusCanceled {
			t.Fatalf("recovered %+v want %d stops", jobs, want)
		}
	}
}

func TestRecordedStopInterruptsBeforeTheJobCanBeRead(t *testing.T) {
	q, database := queueThatFailsOnce(t)
	id := enqueueCancellationWorker(t, q)
	task := claimCancellationWorker(t, q)
	p := NewLocalWorkerPoller(q, q.reads, &countingStartExecutor{}, DefaultWorkersConfig(), discardOutcomeRecorder{})
	run, execution := p.registerExecution(t.Context(), task)
	q.SetRunningCancel(p.Abort)
	go func() {
		select {
		case <-run.Done():
		case <-t.Context().Done():
		}
		p.unregisterExecution(id, execution)
		close(execution.done)
	}()
	database.Arm(jobRead, 2)
	err := q.StopExecution(t.Context(), id)
	if !testdbfixture.IsArmedFailure(err) || !errors.Is(context.Cause(run), context.Canceled) {
		t.Fatalf("stop=%v cause=%v", err, context.Cause(run))
	}
}
