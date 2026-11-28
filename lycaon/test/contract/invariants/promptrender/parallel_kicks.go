package promptrender

import (
	"context"
	"runtime"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

type coordinatorKickResult struct {
	recorder   *hoststate.CoverageTracker
	rendered   int
	violations []string
	err        error
}

func (k *kickSweep) parallelCoordinatorKicks(ctx context.Context, tracker *hoststate.CoverageTracker, reg *anchor.Registry, kicks []string, reps []coordRep) error {
	// Keep at most two kick recorders live alongside the shared authority set.
	workers := min(runtime.GOMAXPROCS(0), 2)
	if workers == 1 {
		return k.coordinatorKicks(ctx, reg, kicks, reps)
	}

	// Each kick owns its render-cache keys. Different kicks can publish in
	// parallel, then combine their observations in original kick order.
	for batch := range slices.Chunk(kicks, workers) {
		results := make([]coordinatorKickResult, len(batch))
		var group sync.WaitGroup
		for i, kick := range batch {
			group.Go(func() {
				result := &results[i]
				taskCtx, fork := tracker.ForkTemplateRecording(ctx)
				result.recorder = fork
				sweep := *k
				sweep.cache = hoststate.NewRenderCache()
				sweep.rendered = 0
				sweep.report = func(violation string) {
					result.violations = append(result.violations, violation)
				}
				result.err = sweep.coordinatorKicks(taskCtx, reg, []string{kick}, reps)
				result.rendered = sweep.rendered
			})
		}
		group.Wait()
		for _, result := range results {
			tracker.MergeTemplateRecording(result.recorder)
			for _, violation := range result.violations {
				k.report(violation)
			}
			k.rendered += result.rendered
			if result.err != nil {
				return result.err
			}
		}
	}
	return nil
}
