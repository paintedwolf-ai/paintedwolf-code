package settings

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
)

// LaunchWriteRules reads the same layers Evaluate does and answers for the
// writes of a program the host only starts. Path rules become file patterns;
// a rule on the write class covers every file. Ask rules answer nothing while
// prompts are off.
func (g *RuleApprovalGate) LaunchWriteRules(ctx context.Context, projectID, projectDir string) confine.WriteRules {
	if g == nil || g.store == nil {
		return confine.WriteRules{}
	}
	scope, ref := ScopeForProjectRef(ProjectRef{ID: projectID, Dir: projectDir})
	cfg := g.store.EffectiveConfig(ref)
	asks := !confine.BypassEnabled() && (cfg.NeverAsk == nil || !*cfg.NeverAsk)
	layers := EffectiveApprovalRuleLayers(ctx, g.store, g.sources.ApprovalRules, scope, ref)
	out := launchFileRules(layers)
	for _, rule := range slices.Concat(layers.Device, layers.Project) {
		if rule.Category != ApprovalCategoryTool || strings.TrimSpace(rule.Pattern) != ToolClassWrite {
			continue
		}
		switch rule.Effect {
		case ApprovalEffectAllow:
		case ApprovalEffectDeny:
			out.Folders = cmp.Or(out.Folders, "tool: "+ToolClassWrite)
		case ApprovalEffectAsk:
			out.Asked = cmp.Or(out.Asked, "tool: "+ToolClassWrite)
		}
	}
	if !asks {
		out.Reviewed, out.Asked = nil, ""
	}
	return out
}

// launchFileRules collects the rules that name files.
func launchFileRules(layers ApprovalRuleLayers) confine.WriteRules {
	var out confine.WriteRules
	for _, rule := range slices.Concat(layers.Device, layers.Project) {
		pattern := strings.TrimSpace(rule.Pattern)
		if rule.Category != ApprovalCategoryPath || pattern == "" {
			continue
		}
		switch rule.Effect {
		case ApprovalEffectAllow:
		case ApprovalEffectDeny:
			out.Refused = append(out.Refused, pattern)
		case ApprovalEffectAsk:
			out.Reviewed = append(out.Reviewed, pattern)
		}
	}
	return out
}
