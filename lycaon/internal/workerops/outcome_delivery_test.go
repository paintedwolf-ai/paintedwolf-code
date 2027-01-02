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

// roundEnding ends a round the poller did not run. before brings job-1 to the
// point where the returned step ends it.
type roundEnding struct {
	held    bool
	before  func(*testing.T, *observedChain, sessiondecisions.Store) func()
	outcome string
}

func roundEndings() map[string]roundEnding {
	stop := func(t *testing.T, c *observedChain) {
		t.Helper()
		_, err := (&worker.CancelService{Queue: c.queue, Tasks: c.tasks}).CancelJob(t.Context(), "job-1", "wrong file")
		testutil.FailErr(t, "stop the round", err)
	}
	return map[string]roundEnding{
		"stopped before it ran": {true, func(t *testing.T, c *observedChain, _ sessiondecisions.Store) func() {
			return func() { stop(t, c) }
		}, "job-1 canceled"},
		"stopped while it waited for an answer": {false, func(t *testing.T, c *observedChain, decisions sessiondecisions.Store) func() {
			claimed := c.claim(t)
			_, err := decisions.Put(t.Context(), api.WorkerDecisionRequest{
				ChildSessionID: "child", WorkerID: claimed.ID, Question: "Which file?", Options: []string{"A", "B"},
			})
			testutil.FailErr(t, "ask", err)
			c.complete(t, claimed, api.CompletionLegStatusPartial)
			return func() { stop(t, c) }
		}, "job-1 canceled"},
		"failed after its claim": {false, func(t *testing.T, c *observedChain, _ sessiondecisions.Store) func() {
			claimed := c.claim(t)
			return func() {
				won, err := c.queue.Fail(t.Context(), claimed, errors.New("claim refused"))
				testutil.FailErr(t, "fail the round", err)
				if !won {
					t.Fatal("the failure lost its claim")
				}
			}
		}, "job-1 failed"},
	}
}

// start admits job-1 on a new worker and returns the step that ends it.
func (e roundEnding) start(t *testing.T) (*observedChain, func()) {
	t.Helper()
	database, services, records, svc, coord, child, workerID := newOrderedFixture(t)
	c := &observedChain{db: database, queue: services.Queue, tasks: services.Tasks, records: records, svc: svc, coord: coord, child: child, worker: workerID}
	if e.held {
		c.admitStatus(t, "job-1", api.WorkerStatusHeld)
	} else {
		c.admit(t, "job-1")
	}
	return c, e.before(t, c, sessiondecisions.NewSQL(database))
}

// The commit that ends a round announces its outcome before it returns, so
// delivery never depends on a later pass.
func TestEndedRoundIsAnnouncedByItsCommit(t *testing.T) {
	for name, ending := range roundEndings() {
		t.Run(name, func(t *testing.T) {
			c, end := ending.start(t)
			select {
			case <-c.queue.Wakes().Outcomes:
			default:
			}
			end()
			select {
			case <-c.queue.Wakes().Outcomes:
			default:
				t.Fatal("the round ended without announcing its outcome")
			}
		})
	}
}

// Whatever ends a round the poller did not run, the poller delivers the outcome
// once, and the worker's next round starts.
func TestEndedRoundLetsTheNextStartWithoutMaintenance(t *testing.T) {
	for name, ending := range roundEndings() {
		t.Run(name, func(t *testing.T) {
			c, end := ending.start(t)

			cfg := worker.DefaultWorkersConfig()
			cfg.Poller.MaintenanceIntervalMs = int(time.Hour / time.Millisecond)
			log := &deliveryLog{}
			poller := worker.NewLocalWorkerPoller(c.queue, c.tasks, log, cfg, log)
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
			if got := log.count(ending.outcome); got != 1 {
				t.Fatalf("%q delivered %d times, want once", ending.outcome, got)
			}
		})
	}
}
