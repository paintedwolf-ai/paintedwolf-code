package workeroutcomes

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/pkg/api"
)

type stubFencedTasks struct {
	FencedTasks
	readFn func(ctx context.Context, jobID string) (*api.WorkerTask, bool, error)
}

func (s stubFencedTasks) ReadTask(ctx context.Context, jobID string) (*api.WorkerTask, bool, error) {
	return s.readFn(ctx, jobID)
}

type stubSummaryTags struct {
	tags []api.WorkerSummaryMeta
}

func (s stubSummaryTags) Append(context.Context, string, SummaryInput) (string, error) {
	return "", nil
}

func (s stubSummaryTags) Tags(context.Context, string) ([]api.WorkerSummaryMeta, error) {
	return s.tags, nil
}

func TestRoundRunningReturnsErrorOnFailedTaskRead(t *testing.T) {
	readErr := errors.New("database locked")
	res := NewResults(ResultPorts{
		Tasks: stubFencedTasks{
			readFn: func(context.Context, string) (*api.WorkerTask, bool, error) {
				return nil, false, readErr
			},
		},
	})
	running, err := res.RoundRunning(t.Context(), "job-1")
	if !errors.Is(err, readErr) {
		t.Fatalf("RoundRunning err = %v, want %v", err, readErr)
	}
	if running {
		t.Fatal("RoundRunning reported running=true on read error")
	}
}

func TestRoundRunningFollowsTheJob(t *testing.T) {
	for name, tc := range map[string]struct {
		task *api.WorkerTask
		want bool
	}{
		"running":     {&api.WorkerTask{Status: api.WorkerStatusRunning}, true},
		"finished":    {&api.WorkerTask{Status: api.WorkerStatusComplete}, false},
		"no such job": {nil, false},
	} {
		results := NewResults(ResultPorts{Tasks: stubFencedTasks{readFn: func(context.Context, string) (*api.WorkerTask, bool, error) {
			return tc.task, tc.task != nil, nil
		}}})
		if got, err := results.RoundRunning(t.Context(), "job-1"); err != nil || got != tc.want {
			t.Errorf("%s: RoundRunning = %v, %v, want %v", name, got, err, tc.want)
		}
	}
}

func TestWorkerSummaryStatusForJobSkipsEarlierDecisionCard(t *testing.T) {
	res := NewResults(ResultPorts{
		Summaries: stubSummaryTags{
			tags: []api.WorkerSummaryMeta{
				{WorkerID: "job-1", Status: api.WorkerSummaryStatusNeedsDecision},
				{WorkerID: "job-1", Status: api.WorkerSummaryStatusComplete},
			},
		},
	})
	got := res.workerSummaryStatusForJob(t.Context(), "parent-1", "job-1")
	if got != string(api.WorkerSummaryStatusComplete) {
		t.Fatalf("workerSummaryStatusForJob = %q, want %q", got, api.WorkerSummaryStatusComplete)
	}
}
