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

// knownUnchanged reports whether every step of the run is known to have changed nothing.
func (run completedToolRun) knownUnchanged() bool {
	out := run.toolCtx.Effects.Out
	return out != nil && out.Command.ChangedNothing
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
