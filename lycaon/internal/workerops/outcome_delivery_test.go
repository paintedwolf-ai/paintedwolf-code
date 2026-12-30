package workerops_test

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	sessiondecisions "github.com/lycaon/lycaon/internal/session/decisions"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/pkg/api"
)

// deliveryLog records what a poller ran and which outcomes it delivered.
type deliveryLog struct {
	mu        sync.Mutex
	ran       []string
	delivered []string
}

func (l *deliveryLog) Execute(_ context.Context, task api.WorkerTask, _ worker.WorkerRunContext) (api.WorkerResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ran = append(l.ran, task.ID)
	return api.WorkerResult{Status: string(api.WorkerSummaryStatusComplete)}, nil
}

func (*deliveryLog) AbortWorkerRuntime(context.Context, api.WorkerTask) error { return nil }

func (l *deliveryLog) OnWorkerComplete(_ context.Context, jobID string, result api.WorkerResult) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.delivered = append(l.delivered, jobID+" "+result.Status)
	return nil
}

func (l *deliveryLog) OnWorkerFailed(_ context.Context, jobID string, _ error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.delivered = append(l.delivered, jobID+" failed")
	return nil
}

func (*deliveryLog) OnOutcomeDelivered(context.Context, api.WorkerTask) {}

func (l *deliveryLog) hasRun(jobID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.ran, jobID)
}

func (l *deliveryLog) count(outcome string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, got := range l.delivered {
		if got == outcome {
			n++
		}
	}
	return n
}

// Whatever ends a round the poller did not run, the commit itself delivers the
// outcome, so the worker's next round starts without a maintenance pass.
func TestEndedRoundLetsTheNextStartWithoutMaintenance(t *testing.T) {
	stop := func(t *testing.T, c *observedChain) {
		t.Helper()
		_, err := (&worker.CancelService{Queue: c.queue, Tasks: c.tasks}).CancelJob(t.Context(), "job-1", "wrong file")
		testutil.FailErr(t, "stop the round", err)
	}
	for name, tc := range map[string]struct {
		before  func(*testing.T, *observedChain, sessiondecisions.Store) func()
		outcome string
	}{
		"stopped before it ran": {func(t *testing.T, c *observedChain, _ sessiondecisions.Store) func() {
			c.enqueue(t, "job-1", api.WorkerStatusHeld)
			_, err := c.records.AdmitRound(t.Context(), c.coord, workerrecords.Op{ID: "admit-job-1"}, c.worker, workerrecords.RoundSpec{
				JobID: "job-1", StartedBy: api.WorkerRoundStartedByInstruction, ExecutionTarget: "local", Instruction: "start job-1",
			})
			testutil.FailErr(t, "admit job-1", err)
			return func() { stop(t, c) }
		}, "job-1 canceled"},
		"stopped while it waited for an answer": {func(t *testing.T, c *observedChain, decisions sessiondecisions.Store) func() {
			c.admit(t, "job-1")
			claimed := c.claim(t)
			testutil.FailErr(t, "ask", decisions.Put(t.Context(), api.WorkerDecisionRequest{
				ChildSessionID: "child", WorkerID: claimed.ID, Question: "Which file?", Options: []string{"A", "B"},
			}))
			c.complete(t, claimed, api.CompletionLegStatusPartial)
			return func() { stop(t, c) }
		}, "job-1 canceled"},
		"failed after its claim": {func(t *testing.T, c *observedChain, _ sessiondecisions.Store) func() {
			c.admit(t, "job-1")
			claimed := c.claim(t)
			return func() {
				won, err := c.queue.Fail(t.Context(), claimed, errors.New("claim refused"))
				testutil.FailErr(t, "fail the round", err)
				if !won {
					t.Fatal("the failure lost its claim")
				}
			}
		}, "job-1 failed"},
	} {
		t.Run(name, func(t *testing.T) {
			database, services, records, svc, coord, child, workerID := newOrderedFixture(t)
			c := &observedChain{queue: services.Queue, tasks: services.Tasks, records: records, svc: svc, coord: coord, child: child, worker: workerID}
			end := tc.before(t, c, sessiondecisions.NewSQL(database))

			cfg := worker.DefaultWorkersConfig()
			cfg.Poller.MaintenanceIntervalMs = int(time.Hour / time.Millisecond)
			log := &deliveryLog{}
			poller := worker.NewLocalWorkerPoller(services.Queue, services.Tasks, log, cfg, log)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- poller.Run(ctx) }()
			defer func() { cancel(); <-done }()
			// A job that runs shows the poller is past its startup recovery.
			c.enqueue(t, "unrelated", api.WorkerStatusPending)
			testutil.WaitFor(t, "the poller claims work", func() bool { return log.hasRun("unrelated") })

			end()
			c.admit(t, "job-2")
			testutil.WaitFor(t, "the next round runs", func() bool { return log.hasRun("job-2") })
			testutil.FailErr(t, "recovery pass", poller.Outcomes.DeliverPending(t.Context()))
			if got := log.count(tc.outcome); got != 1 {
				t.Fatalf("%q delivered %d times, want once", tc.outcome, got)
			}
		})
	}
}
