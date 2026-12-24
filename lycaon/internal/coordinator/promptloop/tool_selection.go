package promptloop

import (
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

// commandOfferOption binds command schema projection to what the surface and a
// project without a folder leave of command, and to progress visibility.
type commandOfferOption struct {
	Effects  []toolcontract.CommandEffectClass `json:"effects,omitempty"`
	Progress bool                              `json:"progress"`
}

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

func (s offerSelection) offer(input, offered tools.ToolMeta, schema modelcall.ToolAuthority, option any, unprojected func(string) (tools.ToolMeta, bool)) {
	if input.Name == toolcontract.ToolPython && unprojected != nil {
		if raw, ok := unprojected(input.Name); ok {
			if granted, valid := tools.PythonDescriptionOption(raw, input); valid {
				input.Description = raw.Description
				schema, option = modelcall.ToolPythonSecrets, granted
			}
		}
	}
	cause, joined := s.joins[input.Name]
	if !joined {
		cause = modelcall.ToolSurface
	}
	s.decisions.Decide(input, offered, cause, schema, option)
}

// Project the plan's callable tools and phase-specific verdict guidance.
func trimCoordinatorToolMetasForPlan(
	selection offerSelection,
	plan toolsurface.Plan,
	surfaceID string,
	rootless bool,
	all []tools.ToolMeta,
	unprojected func(string) (tools.ToolMeta, bool),
	taskAllowlist []string,
	verdictSchema map[string]any,
) []tools.ToolMeta {
	out := make([]tools.ToolMeta, 0, len(all))
	for _, meta := range all {
		if !plan.Immediate(meta.Name) {
			continue
		}
		input := meta
		if meta.Name == toolcontract.ToolCommand && unprojected != nil {
			if raw, ok := unprojected(meta.Name); ok {
				input = raw
			}
		}
		outMeta, schema, option := projectCoordinatorOffer(plan, surfaceID, rootless, meta, taskAllowlist, verdictSchema)
		selection.offer(input, outMeta, schema, option, unprojected)
		out = append(out, outMeta)
	}
	return out
}

// Immediate and deferred offers share the same schema authority.
func projectCoordinatorOffer(plan toolsurface.Plan, surfaceID string, rootless bool, meta tools.ToolMeta, taskAllowlist []string, verdictSchema map[string]any) (tools.ToolMeta, modelcall.ToolAuthority, any) {
	var schema modelcall.ToolAuthority
	var option any
	if meta.Name == toolcontract.ToolSubmitVerdict {
		schema, option = modelcall.ToolVerdict, verdictSchema
		if verdictSchema != nil {
			meta.ArgsSchema = verdictSchema
		}
	}
	outMeta := tools.ProjectProviderToolMeta(meta)
	switch meta.Name {
	case toolcontract.ToolTask, toolcontract.ToolInstructWorker:
		schema, option = modelcall.ToolSpawnScope, taskAllowlist
		outMeta = guard.ApplySpawnAllowlistSchema(outMeta, taskAllowlist)
	case toolcontract.ToolCommand:
		outMeta = projectCoordinatorCommandProgress(outMeta, plan)
		if strings.TrimSpace(surfaceID) != "" {
			authority, err := surfacecatalog.RestrictCommandAuthority(
				sandbox.CommandAuthority{Effects: toolcontract.AllCommandEffects()}, surfaceID, rootless)
			if err != nil {
				// Do not silently fall back to progress authority on a failed declared-surface lookup.
				return outMeta, "", nil
			}
			schema = modelcall.ToolCommandEffects
			option = commandOfferOption{
				Effects:  authority.Effects.Classes(),
				Progress: plan.Immediate(toolcontract.OwnerProgress),
			}
		} else {
			schema, option = modelcall.ToolProgress, plan.Immediate(toolcontract.OwnerProgress)
		}
	}
	return outMeta, schema, option
}
