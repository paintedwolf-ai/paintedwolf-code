package promptrender

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type templateSweep func(context.Context, *CartesianSummary) error

type sweepResult[T any] struct {
	value T
	err   error
}

// Workers take the next sweep as soon as they finish. Merge only after the
// workers join so the first observation and first error follow input order.
func runOrderedSweeps[Job, Result any](jobs []Job, run func(Job) (Result, error), merge func(Result)) error {
	results := make([]sweepResult[Result], len(jobs))
	var next atomic.Int64
	var group sync.WaitGroup
	for range min(len(jobs), runtime.GOMAXPROCS(0)) {
		group.Go(func() {
			for {
				i := int(next.Add(1) - 1)
				if i >= len(jobs) {
					return
				}
				results[i].value, results[i].err = run(jobs[i])
				if results[i].err != nil {
					next.Store(int64(len(jobs)))
					return
				}
			}
		})
	}
	group.Wait()
	for i := range results {
		if results[i].err != nil {
			return results[i].err
		}
		merge(results[i].value)
	}
	return nil
}

type recordedTemplateSweep struct {
	summary CartesianSummary
	fork    *hoststate.CoverageTracker
}

// runTemplateSweeps keeps the first case that produced each equal observation.
func runTemplateSweeps(ctx context.Context, tracker *hoststate.CoverageTracker, sweeps []templateSweep) ([]CartesianSummary, error) {
	summaries := make([]CartesianSummary, 0, len(sweeps))
	err := runOrderedSweeps(sweeps, func(sweep templateSweep) (recordedTemplateSweep, error) {
		taskCtx, fork := tracker.ForkTemplateRecording(ctx)
		result := recordedTemplateSweep{
			summary: CartesianSummary{setCase: fork.SetCase},
			fork:    fork,
		}
		err := sweep(fork.RuleRecordingContext(taskCtx), &result.summary)
		result.summary.setCase = nil
		return result, err
	}, func(result recordedTemplateSweep) {
		tracker.MergeTemplateRecording(result.fork)
		tracker.MergeRuleRecording(result.fork)
		summaries = append(summaries, result.summary)
	})
	return summaries, err
}

func mergeInjectSummaries(dst *CartesianSummary, parts []CartesianSummary) {
	for i := range parts {
		dst.mergeAccumulated(&parts[i])
	}
}
