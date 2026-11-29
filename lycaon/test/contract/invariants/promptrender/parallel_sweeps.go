package promptrender

import (
	"context"
	"runtime"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type templateSweep func(context.Context, *CartesianSummary) error

type templateSweepResult struct {
	summary CartesianSummary
	fork    *hoststate.CoverageTracker
	err     error
}

// runTemplateSweeps merges each batch in input order so equal observations
// keep the first case that would have produced them in a serial sweep.
func runTemplateSweeps(ctx context.Context, tracker *hoststate.CoverageTracker, sweeps []templateSweep) ([]CartesianSummary, error) {
	summaries := make([]CartesianSummary, 0, len(sweeps))
	for batch := range slices.Chunk(sweeps, runtime.GOMAXPROCS(0)) {
		results := make([]templateSweepResult, len(batch))
		var group sync.WaitGroup
		for i, sweep := range batch {
			group.Go(func() {
				result := &results[i]
				taskCtx, fork := tracker.ForkTemplateRecording(ctx)
				result.fork = fork
				result.summary.setCase = fork.SetCase
				result.err = sweep(fork.RuleRecordingContext(taskCtx), &result.summary)
			})
		}
		group.Wait()
		for i := range results {
			result := &results[i]
			if result.err != nil {
				return nil, result.err
			}
			tracker.MergeTemplateRecording(result.fork)
			tracker.MergeRuleRecording(result.fork)
			result.summary.setCase = nil
			summaries = append(summaries, result.summary)
		}
	}
	return summaries, nil
}

func mergeInjectSummaries(dst *CartesianSummary, parts []CartesianSummary) {
	for _, part := range parts {
		dst.InjectAndGuidanceCount += part.InjectAndGuidanceCount
		dst.WorkerArtifactCount += part.WorkerArtifactCount
		dst.Violations = append(dst.Violations, part.Violations...)
	}
}
