package promptrender

import (
	"context"
	"runtime"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type templateSweep func(context.Context, *CartesianSummary) error

type sweepResult[T any] struct {
	value T
	err   error
}

// runOrderedSweeps joins each bounded batch in input order.
func runOrderedSweeps[Job, Result any](jobs []Job, run func(Job) (Result, error), merge func(Result)) error {
	for batch := range slices.Chunk(jobs, runtime.GOMAXPROCS(0)) {
		results := make([]sweepResult[Result], len(batch))
		var group sync.WaitGroup
		for i, job := range batch {
			group.Go(func() {
				results[i].value, results[i].err = run(job)
			})
		}
		group.Wait()
		for i := range results {
			result := &results[i]
			if result.err != nil {
				return result.err
			}
			merge(result.value)
		}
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
	for _, part := range parts {
		dst.InjectAndGuidanceCount += part.InjectAndGuidanceCount
		dst.WorkerArtifactCount += part.WorkerArtifactCount
		dst.Violations = append(dst.Violations, part.Violations...)
	}
}
