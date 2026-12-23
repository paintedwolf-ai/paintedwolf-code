package app

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/questionledgers"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/internal/workcount/workcounttest"
	"github.com/lycaon/lycaon/pkg/api"
)

const redeliveryLoop = "app.PresentationRedelivery"

func presentationTestHost(t *testing.T, tasks testTasks) (*db.Store, *presentationHost) {
	t.Helper()
	setupanchor.Install()
	database := testdbfixture.Open(t, "presentation-release.db")
	testdbseed.InsertSession(t, database, "coord", testdbseed.DefaultProjectID)
	return database, newPresentationHost(t, database, &sqlTranscript{database: database}, tasks)
}

func finishedTask(id string, at time.Time) api.WorkerTask {
	return api.WorkerTask{ID: id, ParentSessionID: "coord", Status: api.WorkerStatusComplete, CompletedAt: &at}
}

func finishWorker(t *testing.T, h *presentationHost, jobID string, status api.WorkerSummaryStatus) {
	t.Helper()
	testutil.FailErr(t, "finish "+jobID, h.workers.OnWorkerComplete(t.Context(), jobID, api.WorkerResult{Status: string(status)}))
	h.turnsDone(t.Context())
}

// With nothing outstanding, redelivery reads the store once at boot and once
// per backstop interval, and wakes at no other time.
func TestIdleRedeliveryReadsOnlyAtBootAndBackstop(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, h := presentationTestHost(t, testTasks{})
		statements := func() int64 { return workcount.Snapshot()["store_statements_by_loop"][redeliveryLoop] }
		early := func() int64 { return workcount.Snapshot()["scheduled_wakes"][redeliveryLoop] }
		statementsBefore, earlyBefore := statements(), early()
		workcounttest.CheckPeriodic(t, redeliveryLoop, presentationBackstopInterval, h.redelivery.Run)
		if got := statements() - statementsBefore; got != 3 {
			t.Fatalf("statements for a boot and two backstops = %d, want 3", got)
		}
		if got := early() - earlyBefore; got != 0 {
			t.Fatalf("early wakes while idle = %d, want 0", got)
		}
	})
}

// Every way a claim ends undelivered starts a pass, which delivers it before
// the backstop is due.
func TestEveryReleasedClaimIsDeliveredBeforeTheBackstop(t *testing.T) {
	finishedAt := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	task := finishedTask("job-1", finishedAt)
	key := workerOccurrenceKey(questionledgers.TaskPresentationWorkerTerminal, task)
	cases := map[string]func(t *testing.T, database *db.Store, h *presentationHost, start func()){
		"boot": func(t *testing.T, database *db.Store, _ *presentationHost, start func()) {
			reserveAbandoned(t, database, questionledgers.TaskPresentationWorkerTerminal, questionledgers.WorkerCompletionID(task.ID, task.CompletedAt), "coord")
			start()
		},
		"turn refused": func(t *testing.T, _ *db.Store, h *presentationHost, start func()) {
			start()
			h.failTurn.Store(true)
			finishWorker(t, h, task.ID, api.WorkerSummaryStatusComplete)
			h.failTurn.Store(false)
		},
		"delivery not recorded": func(t *testing.T, _ *db.Store, h *presentationHost, start func()) {
			start()
			h.failSettlement.Store(true)
			finishWorker(t, h, task.ID, api.WorkerSummaryStatusComplete)
			h.failSettlement.Store(false)
		},
		"guidance queue overflow": func(t *testing.T, _ *db.Store, h *presentationHost, start func()) {
			start()
			h.turnsOpen.Store(false)
			finishWorker(t, h, task.ID, api.WorkerSummaryStatusComplete)
			h.turnsOpen.Store(true)
			for i := range kick.MaxQueuedGuidance {
				h.rt.Kicks().QueuePendingText("coord", "Other guidance.", fmt.Sprintf("other-%d", i))
			}
		},
	}
	for name, release := range cases {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				database, h := presentationTestHost(t, testTasks{task.ID: task})
				h.turnsOpen.Store(true)
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan error, 1)
				start := func() {
					go func() { done <- h.redelivery.Run(ctx) }()
					synctest.Wait()
				}
				release(t, database, h, start)
				// Retries back off, and none waits for the backstop.
				time.Sleep(presentationBackstopInterval / 2)
				synctest.Wait()
				row := readPresentation(t, database, "coord", key)
				if want := questionledgers.DeterministicPresentationMessageID("coord", key); row.state != "presented" || row.receipt != want {
					t.Fatalf("released claim = %+v", row)
				}
				var delivered int
				testutil.FailErr(t, "count deliveries", database.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM messages WHERE id = ?`, row.receipt).Scan(&delivered))
				if delivered != 1 {
					t.Fatalf("deliveries = %d, want 1", delivered)
				}
				cancel()
				<-done
			})
		})
	}
}

// A session whose turns keep being refused is tried ever less often, and is
// told once a turn opens.
func TestRefusedTurnsAreRetriedEverLessOften(t *testing.T) {
	task := finishedTask("job-1", time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC))
	key := workerOccurrenceKey(questionledgers.TaskPresentationWorkerTerminal, task)
	synctest.Test(t, func(t *testing.T) {
		database, h := presentationTestHost(t, testTasks{task.ID: task})
		h.turnsOpen.Store(true)
		h.failTurn.Store(true)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- h.redelivery.Run(ctx) }()
		synctest.Wait()
		finishWorker(t, h, task.ID, api.WorkerSummaryStatusComplete)
		var generations []int64
		for wait := presentationRetryMin; wait < presentationBackstopInterval/2; wait *= 2 {
			time.Sleep(wait)
			synctest.Wait()
			generations = append(generations, readPresentation(t, database, "coord", key).generation)
		}
		for i, generation := range generations {
			if want := int64(i + 2); generation != want {
				t.Fatalf("claims after each doubled wait = %v, want one more each time", generations)
			}
		}
		h.failTurn.Store(false)
		time.Sleep(presentationBackstopInterval)
		synctest.Wait()
		if row := readPresentation(t, database, "coord", key); row.state != "presented" || messageCount(t, database, "coord") != 1 {
			t.Fatalf("once a turn opens = %+v, messages %d", row, messageCount(t, database, "coord"))
		}
		cancel()
		<-done
	})
}

// A pass leaves a claim alone while a queued kick carries it, so the turn that
// takes the kick settles the claim it was given.
func TestPassBetweenWakeAndTurnKeepsTheClaim(t *testing.T) {
	task := finishedTask("job-1", time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC))
	database, h := presentationTestHost(t, testTasks{task.ID: task})
	finishWorker(t, h, task.ID, api.WorkerSummaryStatusComplete)
	testutil.FailErr(t, "pass before the turn", h.redelivery.Pass(t.Context()))
	h.turnsDone(t.Context())
	testutil.FailErr(t, "turn", h.guidance.DeliverPending(t.Context(), "coord"))
	row := readPresentation(t, database, "coord", workerOccurrenceKey(questionledgers.TaskPresentationWorkerTerminal, task))
	if row.state != "presented" || row.generation != 1 || messageCount(t, database, "coord") != 1 {
		t.Fatalf("claim = %+v, messages %d", row, messageCount(t, database, "coord"))
	}
}

// A job that stops for a decision, is answered and then finishes tells its
// coordinator twice: once for the question and once for the result.
func TestResumedJobPresentsEachCompletion(t *testing.T) {
	asked := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)
	task := finishedTask("job-1", asked)
	database, h := presentationTestHost(t, testTasks{task.ID: task})
	h.turnsOpen.Store(true)
	finishWorker(t, h, task.ID, api.WorkerSummaryStatusNeedsDecision)
	question := readPresentation(t, database, "coord", workerOccurrenceKey(questionledgers.TaskPresentationWorkerTerminal, task))
	done := finishedTask(task.ID, asked.Add(time.Hour))
	h.tasks[task.ID] = done
	finishWorker(t, h, task.ID, api.WorkerSummaryStatusComplete)
	result := readPresentation(t, database, "coord", workerOccurrenceKey(questionledgers.TaskPresentationWorkerTerminal, done))
	if question.state != "presented" || result.state != "presented" || question.receipt == result.receipt || messageCount(t, database, "coord") != 2 {
		t.Fatalf("question %+v, result %+v, messages %d", question, result, messageCount(t, database, "coord"))
	}
}

// A completion its job has left behind is closed without a message; the job is
// running again and tells its coordinator when it next finishes.
func TestSupersededCompletionIsNotPresented(t *testing.T) {
	task := finishedTask("job-1", time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC))
	running := task
	running.CompletedAt = nil
	database, h := presentationTestHost(t, testTasks{task.ID: running})
	h.turnsOpen.Store(true)
	key := reserveAbandoned(t, database, questionledgers.TaskPresentationWorkerTerminal, questionledgers.WorkerCompletionID(task.ID, task.CompletedAt), "coord")
	testutil.FailErr(t, "pass", h.redelivery.Pass(t.Context()))
	h.turnsDone(t.Context())
	if row := readPresentation(t, database, "coord", key); row.state != "presented" || messageCount(t, database, "coord") != 0 || h.turns.Load() != 0 {
		t.Fatalf("superseded completion = %+v, turns %d", row, h.turns.Load())
	}
}

// Stopping a session withdraws what it had queued, for good.
func TestStoppedSessionRetiresItsQueuedClaim(t *testing.T) {
	task := finishedTask("job-1", time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC))
	database, h := presentationTestHost(t, testTasks{task.ID: task})
	finishWorker(t, h, task.ID, api.WorkerSummaryStatusComplete)
	h.rt.CoordinatorLoop().Nudges.ClearPending("coord", api.WakeReasonUserStopped)
	h.rt.Kicks().ClearPending("coord")
	h.turnsOpen.Store(true)
	testutil.FailErr(t, "pass after the stop", h.redelivery.Pass(t.Context()))
	h.turnsDone(t.Context())
	row := readPresentation(t, database, "coord", workerOccurrenceKey(questionledgers.TaskPresentationWorkerTerminal, task))
	if row.state != "presented" || messageCount(t, database, "coord") != 0 || h.turns.Load() != 0 {
		t.Fatalf("stopped session's claim = %+v, turns %d", row, h.turns.Load())
	}
}

// A completion that ends a wait is told by the wait's result. The claim settles
// with the wait, so no pass tells it again.
func TestWaitResultSettlesTheClaimItConsumed(t *testing.T) {
	task := finishedTask("job-1", time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC))
	database, h := presentationTestHost(t, testTasks{task.ID: task})
	h.turnsOpen.Store(true)
	waits := &await.Store{DB: database}
	lease, err := waits.Arm(t.Context(), await.Lease{
		SessionID: "coord", RootSessionID: "coord", ProjectID: testdbseed.DefaultProjectID, ToolCallID: "wait-1", ProfileID: "coordinator",
		Deadline: time.Now().Add(time.Hour), Conditions: []await.Condition{{Kind: "next_worker_done"}},
	})
	testutil.FailErr(t, "arm wait", err)
	testutil.FailErr(t, "recover waits", loopwake.RecoverWaitLeases(t.Context(), h.rt.CoordinatorLoop().Subscriptions, waits))
	t.Cleanup(func() { h.rt.CoordinatorLoop().ForgetSession(context.WithoutCancel(t.Context()), "coord") })
	finishWorker(t, h, task.ID, api.WorkerSummaryStatusComplete)
	row := readPresentation(t, database, "coord", workerOccurrenceKey(questionledgers.TaskPresentationWorkerTerminal, task))
	var status string
	testutil.FailErr(t, "read wait", database.QueryRowContext(t.Context(), `SELECT status FROM wait_leases WHERE id = ?`, lease.ID).Scan(&status))
	if status != "resolved" || row.state != "presented" || h.resumes.Load() != 1 {
		t.Fatalf("wait %q, claim %+v, resumes %d", status, row, h.resumes.Load())
	}
	testutil.FailErr(t, "pass after the wait", h.redelivery.Pass(t.Context()))
	h.turnsDone(t.Context())
	if messageCount(t, database, "coord") != 0 || h.turns.Load() != 0 {
		t.Fatalf("completion told again: messages %d, turns %d", messageCount(t, database, "coord"), h.turns.Load())
	}
}
