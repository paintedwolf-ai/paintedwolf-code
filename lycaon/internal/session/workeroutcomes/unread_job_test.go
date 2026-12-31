package workeroutcomes_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/pkg/api"
)

var errUnreadJob = errors.New("sqlite busy")

type unreadJobs struct {
	workeroutcomes.FencedTasks
	err error
}

func (j unreadJobs) ReadTask(context.Context, string) (*api.WorkerTask, bool, error) {
	return nil, false, j.err
}

func (unreadJobs) ParentGeneration(context.Context, string) (int64, error) { return 0, nil }

// Every answer about a finished job reports a job that could not be read, and
// only that: a job that is not there is an answer of its own.
func TestAnUnreadableJobIsNotAnAbsentOne(t *testing.T) {
	answers := map[string]func(context.Context, *workeroutcomes.Results) error{
		"still owed": func(ctx context.Context, r *workeroutcomes.Results) error {
			owed, _, err := r.CompletionOwed(ctx, "coord", "job-1")
			if !owed {
				t.Error("a job nobody has dealt with is not owed")
			}
			return err
		},
		"notice": func(ctx context.Context, r *workeroutcomes.Results) error {
			_, err := r.ObserveCompletion(ctx, "coord", "job-1")
			return err
		},
		"envelope": func(ctx context.Context, r *workeroutcomes.Results) error {
			_, err := r.EnvelopeForTerminal(ctx, "coord", "job-1")
			return err
		},
		"identity": func(ctx context.Context, r *workeroutcomes.Results) error {
			_, _, err := r.TaskByID(ctx, "job-1")
			return err
		},
		"running": func(ctx context.Context, r *workeroutcomes.Results) error {
			_, err := r.RoundRunning(ctx, "job-1")
			return err
		},
	}
	for name, ask := range answers {
		t.Run(name, func(t *testing.T) {
			for _, want := range []error{nil, errUnreadJob} {
				results := workeroutcomes.NewResults(workeroutcomes.ResultPorts{
					Tasks: unreadJobs{err: want}, Digests: workeroutcomes.NewDigests(),
				})
				if err := ask(t.Context(), results); !errors.Is(err, want) {
					t.Errorf("read error %v answered with %v", want, err)
				}
			}
		})
	}
}
