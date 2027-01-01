package promptloop

import (
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/pkg/api"
)

// advancesRepetitionContext distinguishes material progress from bookkeeping.
func (run completedToolRun) advancesRepetitionContext() bool {
	if !run.contract.MutatesWorld() {
		return false
	}
	facts := guidance.ToolResultFacts{}
	if run.toolCtx.Effects.Out != nil {
		facts = run.toolCtx.Effects.Out.Facts
	}
	return facts.WorkflowAdvanced == nil || *facts.WorkflowAdvanced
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
