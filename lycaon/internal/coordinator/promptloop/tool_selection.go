package promptloop

import (
	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// offerSelection follows plan promotion through the final schema projection.
type offerSelection struct {
	decisions modelcall.ToolSelection
	joins     map[string]modelcall.ToolAuthority
}

func newOfferSelection() offerSelection {
	return offerSelection{decisions: make(modelcall.ToolSelection), joins: make(map[string]modelcall.ToolAuthority)}
}

func (s offerSelection) promote(plan toolsurface.Plan, cause modelcall.ToolAuthority, names ...string) toolsurface.Plan {
	for _, name := range names {
		if !plan.Immediate(name) {
			s.joins[name] = cause
		}
	}
	return plan.Promote(names...)
}

func (s offerSelection) withhold(plan toolsurface.Plan, all []tools.ToolMeta) {
	for _, meta := range all {
		if plan.Deferred(meta.Name) {
			s.decisions.Withhold(meta.Name, modelcall.ToolDeferred)
		} else if !plan.Immediate(meta.Name) {
			s.decisions.Withhold(meta.Name, modelcall.ToolExcluded)
		}
	}
}

func (s offerSelection) offer(input, offered tools.ToolMeta, schema modelcall.ToolAuthority, option any) {
	cause, joined := s.joins[input.Name]
	if !joined {
		cause = modelcall.ToolSurface
	}
	s.decisions.Decide(input, offered, cause, schema, option)
}

// Project the plan's callable tools and phase-specific verdict guidance.
func trimCoordinatorToolMetasForPlan(selection offerSelection, plan toolsurface.Plan, all []tools.ToolMeta, taskAllowlist []string, verdictSchema map[string]any) []tools.ToolMeta {
	out := make([]tools.ToolMeta, 0, len(all))
	for _, meta := range all {
		if !plan.Immediate(meta.Name) {
			continue
		}
		outMeta, schema, option := projectCoordinatorOffer(plan, meta, taskAllowlist, verdictSchema)
		selection.offer(meta, outMeta, schema, option)
		out = append(out, outMeta)
	}
	return out
}

// Immediate and deferred offers share the same schema authority.
func projectCoordinatorOffer(plan toolsurface.Plan, meta tools.ToolMeta, taskAllowlist []string, verdictSchema map[string]any) (tools.ToolMeta, modelcall.ToolAuthority, any) {
	var schema modelcall.ToolAuthority
	var option any
	if meta.Name == "submit_verdict" {
		schema, option = modelcall.ToolVerdict, verdictSchema
		if verdictSchema != nil {
			meta.ArgsSchema = verdictSchema
		}
	}
	outMeta := tools.ProjectProviderToolMeta(meta)
	switch meta.Name {
	case "task", "instruct_worker":
		schema, option = modelcall.ToolSpawnScope, taskAllowlist
		outMeta = guard.ApplySpawnAllowlistSchema(outMeta, taskAllowlist)
	case "command":
		schema, option = modelcall.ToolProgress, plan.Immediate(progress.AuthoringToolID)
		outMeta = projectCoordinatorCommandProgress(outMeta, plan)
	}
	return outMeta, schema, option
}
