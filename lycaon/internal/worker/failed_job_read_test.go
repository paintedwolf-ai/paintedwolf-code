package worker

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

var errJobUnreadable = errors.New("job unreadable")

// failingReads fails the next reads of a job.
type failingReads struct {
	WorkerQueue
	failures int
}

func (q *failingReads) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	if q.failures > 0 {
		q.failures--
		return nil, false, errJobUnreadable
	}
	return q.WorkerQueue.ReadTask(ctx, jobID)
}

type recordedCancellations []string

func (r *recordedCancellations) Append(_ context.Context, _ string, in workeroutcomes.CancellationInput) error {
	*r = append(*r, in.JobID)
	return nil
}

func (*recordedCancellations) Terminal(context.Context, string, string) {}

// A job that cannot be read is not a missing job. Every way to end one says so,
// records nothing from the failed read, and works when it is tried again.
func TestJobIsNotEndedFromAFailedRead(t *testing.T) {
	const reason = "fixture stopped"
	for name, arrange := range map[string]func(q *failingReads, jobID string) (end func(context.Context) error, recorded func() int){
		"a person cancels": func(q *failingReads, jobID string) (func(context.Context) error, func() int) {
			records := &recordedCancellations{}
			service := &CancelService{Queue: q, Cancellations: records, Events: records}
			return func(ctx context.Context) error {
				_, err := service.CancelJob(ctx, jobID, reason)
				return err
			}, func() int { return len(*records) }
		},
		"the report is compiled": func(q *failingReads, jobID string) (func(context.Context) error, func() int) {
			reports := 0
			return func(ctx context.Context) error {
				result, err := cancellationResultForJob(ctx, q, jobID, ChangeReportDeps{})
				if result != nil {
					reports++
				}
				return err
			}, func() int { return reports }
		},
		"its runtime is released": func(q *failingReads, jobID string) (func(context.Context) error, func() int) {
			executor := &parkedRuntimeExecutor{}
			poller := NewLocalWorkerPoller(q, executor, DefaultWorkersConfig(), discardOutcomeRecorder{})
			return func(ctx context.Context) error { return poller.Abort(ctx, jobID) }, func() int {
				if executor.stopped == "" {
					return 0
				}
				return 1
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			base := cancellationQueue(t)
			jobID := enqueueCancellationWorker(t, base)
			testdbseed.InsertSession(t, base.db, "child", testdbseed.DefaultProjectID)
			testutil.FailErr(t, "bind child", base.SetChildSessionID(t.Context(), jobID, "child"))
			end, recorded := arrange(&failingReads{WorkerQueue: base, failures: 1}, jobID)
			if err := end(t.Context()); !errors.Is(err, errJobUnreadable) || recorded() != 0 {
				t.Fatalf("with an unreadable job: err=%v records=%d, want the read failure and none", err, recorded())
			}
			if err := end(t.Context()); err != nil || recorded() != 1 {
				t.Fatalf("tried again: err=%v records=%d, want one", err, recorded())
			}
		})
	}
}
