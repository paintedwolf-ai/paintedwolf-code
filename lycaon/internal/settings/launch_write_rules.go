package settings

import (
	"cmp"
	"context"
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
	var out confine.WriteRules
	for _, rules := range [][]ApprovalRule{layers.Device, layers.Project} {
		for _, rule := range rules {
			pattern := strings.TrimSpace(rule.Pattern)
			deny, ask := rule.Effect == ApprovalEffectDeny, rule.Effect == ApprovalEffectAsk && asks
			switch {
			case pattern == "" || !deny && !ask:
			case rule.Category == ApprovalCategoryTool && pattern == ToolClassWrite && deny:
				out.Folders = cmp.Or(out.Folders, "tool: "+pattern)
			case rule.Category == ApprovalCategoryTool && pattern == ToolClassWrite:
				out.Asked = cmp.Or(out.Asked, "tool: "+pattern)
			case rule.Category == ApprovalCategoryPath && deny:
				out.Refused = append(out.Refused, pattern)
			case rule.Category == ApprovalCategoryPath:
				out.Reviewed = append(out.Reviewed, pattern)
			}
		}
	}
	return out
}
