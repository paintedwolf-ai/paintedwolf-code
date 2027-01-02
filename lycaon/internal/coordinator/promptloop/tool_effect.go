package promptloop

import (
	"github.com/lycaon/lycaon/pkg/api"
)

// advancesRepetitionContext distinguishes material progress from bookkeeping.
func (run completedToolRun) advancesRepetitionContext() bool {
	if !run.contract.MutatesWorld() {
		return false
	}
	return run.toolCtx.Effects.Out.AdvancesWork()
}

type batchProgressOutcome struct{ Advanced, Blocked bool }

// observe consumes settled invocation facts before transcript projection.
func (out *batchProgressOutcome) observe(advanced bool, result *api.ToolResult) {
	if result == nil {
		return
	}
	if result.Outcome.IsUnsuccessful() {
		out.Blocked = true
	} else {
		out.Advanced = out.Advanced || advanced
	}
}
