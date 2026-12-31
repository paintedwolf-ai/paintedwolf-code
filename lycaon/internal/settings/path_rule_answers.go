package settings

import (
	"slices"

	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/sensitivepath"
)

// A saved approval answers a path rule for the files it was given for: a path
// approval for its path or folder, and an exact approval for the files that its
// own card named because of a rule. An approval of a tool or a command does not.

// withRuledFiles names the files of the action that a path rule asks about. A
// file that a call found keeps the list of its call.
func withRuledFiles(layers ApprovalRuleLayers, action hitl.ProposedAction) hitl.ProposedAction {
	if action.Invocation.RuledFiles != nil {
		return action
	}
	ruled := []string{}
	for _, rule := range slices.Concat(layers.Device, layers.Project) {
		if rule.Category != ApprovalCategoryPath || rule.Effect != ApprovalEffectAsk {
			continue
		}
		for _, file := range pathRuleFiles(rule, action) {
			if name := ruledFile(file); !slices.Contains(ruled, name) {
				ruled = append(ruled, name)
			}
		}
	}
	action.Invocation.RuledFiles = ruled
	return action
}

func ruledFile(file gate.RuleFile) string { return string(file.Mode) + ":" + file.Path }

// unansweredRules drops the rules that a saved approval of the action answers.
func (g *RuleApprovalGate) unansweredRules(rules []ApprovalRule, cfg ApprovalConfig, action hitl.ProposedAction, actionLeased bool) []ApprovalRule {
	exact := g.ruledFilesLeased(cfg, action)
	return slices.DeleteFunc(slices.Clone(rules), func(rule ApprovalRule) bool {
		switch {
		case rule.Category == ApprovalCategoryHostResource:
			return false
		case rule.Category != ApprovalCategoryPath || rule.Effect != ApprovalEffectAsk:
			return actionLeased
		}
		files := pathRuleFiles(rule, action)
		return len(files) > 0 && !slices.ContainsFunc(files, func(file gate.RuleFile) bool {
			return !(exact && slices.Contains(action.Invocation.RuledFiles, ruledFile(file))) && !g.pathGrantAnswers(cfg, action, file)
		})
	})
}

func (g *RuleApprovalGate) pathGrantAnswers(cfg ApprovalConfig, action hitl.ProposedAction, file gate.RuleFile) bool {
	target := &gate.FileTarget{Path: file.Path, Mode: file.Mode}
	mode := sensitivepath.ModeRead
	if file.Mode == gate.ModeWrite {
		mode = sensitivepath.ModeWrite
	}
	_, target.Sensitive = g.sources.Locations.ClassifyResolved(file.Path, mode)
	return grantedPathCoversTarget(g, cfg.Grants, action, target)
}

// ruledFilesLeased reports an exact approval whose card named the same files
// because of a path rule.
func (g *RuleApprovalGate) ruledFilesLeased(cfg ApprovalConfig, action hitl.ProposedAction) bool {
	if len(action.Invocation.RuledFiles) == 0 {
		return false
	}
	key := hitl.ExactApprovalKey(action)
	witness := hitl.BoundaryWitness(action.Execution.Contained)
	holds := func(grant hitl.ApprovalGrant) bool {
		return slices.Contains(grant.ExactActionSet, key) && grantMatchesAction(grant, action)
	}
	if g.grants != nil && slices.ContainsFunc(g.grants.live(action.Scope.ChatSession()), func(grant hitl.ApprovalGrant) bool {
		return hitl.WitnessEqual(grant.Witness, witness) && holds(grant)
	}) {
		return true
	}
	return slices.ContainsFunc(cfg.Grants, func(grant ApprovalGrant) bool {
		return durableWitnessMatches(grant, witness) && holds(grant.ToDomain())
	})
}
