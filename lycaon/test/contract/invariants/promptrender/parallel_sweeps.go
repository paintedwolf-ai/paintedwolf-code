package promptrender

import (
	"context"
	"runtime"
	"sync"

	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type templateSweep func(context.Context, *CartesianSummary) error

// Claim sweeps in order. At the first failure all earlier sweeps have
// already started, so they still determine the merged prefix and error.
func runOrderedSweeps[Job, Result any](jobs []Job, run func(Job) (Result, error), merge func(Result)) error {
	var mu sync.Mutex
	next, cursor, end := 0, 0, len(jobs)
	var firstErr error
	pending := make(map[int]Result)
	var group sync.WaitGroup
	for range min(len(jobs), runtime.GOMAXPROCS(0)) {
		group.Go(func() {
			mu.Lock()
			for next < end {
				i := next
				next++
				mu.Unlock()
				value, err := run(jobs[i])
				mu.Lock()
				if i >= end {
					break
				}
				if err != nil {
					end, firstErr = i, err
					break
				}
				// Release completed recording forks as soon as their
				// predecessors have merged, even while later sweeps run.
				pending[i] = value
				for {
					v, ok := pending[cursor]
					if !ok {
						break
					}
					merge(v)
					delete(pending, cursor)
					cursor++
				}
			}
			mu.Unlock()
		})
	}
	group.Wait()
	return firstErr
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
