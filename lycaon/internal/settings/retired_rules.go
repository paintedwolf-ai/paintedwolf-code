package settings

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// retiredRuleMatches applies a rule written for a retired tool to the
// operations that do now what that tool did. Rules only deny or ask, so a
// match never grants anything.
func retiredRuleMatches(pattern string, action hitl.ProposedAction) bool {
	return slices.ContainsFunc(action.Invocation.FormerTools(), func(name string) bool { return matchGlob(pattern, name) })
}

// RetiredRuleError refuses a new rule that names a retired tool.
type RetiredRuleError struct {
	Index int
	Tool  string
	// Use is the name to write instead; empty when nothing replaces the tool.
	Use []string
}

func (e *RetiredRuleError) Error() string {
	if len(e.Use) == 0 {
		return fmt.Sprintf("%q is no longer a tool, so a rule cannot name it", e.Tool)
	}
	return fmt.Sprintf("%q is no longer a tool; use %s", e.Tool, strings.Join(e.Use, " or "))
}

// refuseNewRetiredRules refuses the first name in next that names a retired
// tool and is not in stored already. A stored rule keeps protecting, so saving
// it again beside other changes is allowed.
func refuseNewRetiredRules(next, stored []string) error {
	for i, raw := range next {
		name := strings.TrimSpace(raw)
		if name == "" || name == ToolClassWrite || slices.Contains(stored, name) {
			continue
		}
		if _, live := toolcontract.Lookup(name); live {
			continue
		}
		retirement, retired := toolcontract.Retired(name)
		if !retired {
			continue
		}
		refusal := &RetiredRuleError{Index: i, Tool: name}
		switch {
		case toolcontract.RetiredEditor(name):
			refusal.Use = []string{ToolClassWrite}
		case toolcontract.IsCommandOperation(name):
			forms, _ := toolcontract.RetiredCommandForms(name)
			refusal.Use = forms
		case !slices.Contains(retirement.Successors, toolcontract.ToolCommand):
			refusal.Use = slices.Clone(retirement.Successors)
		}
		return refusal
	}
	return nil
}

func approvalRuleTools(rules []ApprovalRule) []string {
	names := make([]string, len(rules))
	for i, rule := range rules {
		if rule.Category == ApprovalCategoryTool {
			names[i] = strings.TrimSpace(rule.Pattern)
		}
	}
	return names
}

func reviewRuleTools(rules []ContentReviewRule) []string {
	names := make([]string, len(rules))
	for i, rule := range rules {
		names[i] = strings.TrimSpace(rule.Tool)
	}
	return names
}
