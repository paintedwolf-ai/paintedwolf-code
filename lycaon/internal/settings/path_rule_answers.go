package settings

import (
	"slices"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/sensitivepath"
)

// A saved approval answers a path rule for the files it was given for: a path
// approval for its path or folder, and an exact approval for the files that its
// own card named because of a rule. An approval of a tool or a command does not.
// An approval of a file says nothing about the own name of a link to it.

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

func ruledFile(file gate.RuleFile) string {
	name := string(file.Mode) + ":" + file.Path
	if file.Link != "" {
		name += "\x00" + file.Link
	}
	return name
}

// savedAnswers are the saved approvals that can answer the path rules of one
// action.
type savedAnswers struct {
	gate   *RuleApprovalGate
	cfg    ApprovalConfig
	action hitl.ProposedAction
}

// unanswered drops the rules that a saved approval of the action answers.
// actionLeased reports an approval of the action as such.
func (a savedAnswers) unanswered(rules []ApprovalRule, actionLeased bool) []ApprovalRule {
	exact := a.exactApproval()
	return slices.DeleteFunc(slices.Clone(rules), func(rule ApprovalRule) bool {
		switch {
		case rule.Category == ApprovalCategoryHostResource:
			return false
		case rule.Category != ApprovalCategoryPath || rule.Effect != ApprovalEffectAsk:
			return actionLeased
		}
		files, key := pathRuleFiles(rule, a.action), pathrule.Key(rule.Source.Folder, rule.Pattern)
		return len(files) > 0 && !slices.ContainsFunc(files, func(file gate.RuleFile) bool {
			return !(exact && slices.Contains(a.action.Invocation.RuledFiles, ruledFile(file))) && !a.pathApproval(file, key)
		})
	})
}

// pathApproval reports an approval of the file whose card named the rule.
func (a savedAnswers) pathApproval(file gate.RuleFile, rule string) bool {
	target := &gate.FileTarget{Path: file.Path, Mode: file.Mode}
	mode := sensitivepath.ModeRead
	if file.Mode == gate.ModeWrite {
		mode = sensitivepath.ModeWrite
	}
	_, target.Sensitive = a.gate.sources.Locations.ClassifyResolved(file.Path, mode)
	return grantedPathCoversTarget(a.gate, a.cfg.Grants, a.action, target, rule) && (file.Link == "" || a.linkApproval(file, rule))
}

// linkApproval reports a path approval that was given for the link itself, or
// for a folder it lies in.
func (a savedAnswers) linkApproval(file gate.RuleFile, rule string) bool {
	access := pathgrant.AccessRead
	if file.Mode == gate.ModeWrite {
		access = pathgrant.AccessWrite
	}
	return slices.ContainsFunc(a.gate.pathGrants(a.cfg.Grants, a.action), func(grant hitl.ApprovalGrant) bool {
		place := *grant.Predicate.Path
		if !place.Answers([]string{rule}) {
			return false
		}
		if place.Tree {
			return pathgrant.CoversCanonicalTarget(place, file.Link, access)
		}
		return place.Access.Permits(access) && confine.PathEqual(pathgrant.NamedLink(grant.ApprovedPath, pathgrant.Canonical(place.Path)), file.Link)
	})
}

// exactApproval reports an exact approval whose card named the same files
// because of a path rule.
func (a savedAnswers) exactApproval() bool {
	if len(a.action.Invocation.RuledFiles) == 0 {
		return false
	}
	key := hitl.ExactApprovalKey(a.action)
	witness := hitl.BoundaryWitness(a.action.Execution.Contained)
	holds := func(grant hitl.ApprovalGrant) bool {
		return slices.Contains(grant.ExactActionSet, key) && grantMatchesAction(grant, a.action)
	}
	if grants := a.gate.grants; grants != nil && slices.ContainsFunc(grants.live(a.action.Scope.ChatSession()), func(grant hitl.ApprovalGrant) bool {
		return hitl.WitnessEqual(grant.Witness, witness) && holds(grant)
	}) {
		return true
	}
	return slices.ContainsFunc(a.cfg.Grants, func(grant ApprovalGrant) bool {
		return durableWitnessMatches(grant, witness) && holds(grant.ToDomain())
	})
}
