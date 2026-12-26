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

type retiredRuleEntry struct {
	tool  string
	scope string
}

// refuseNewRetiredRules refuses the first entry in next that names a retired
// tool beyond the exact stored rules already present in this layer. Each stored
// rule counts once and must match both tool name and what it applies to.
func refuseNewRetiredRules(next, stored []retiredRuleEntry) error {
	remaining := make(map[retiredRuleEntry]int, len(stored))
	for _, entry := range stored {
		if entry.tool != "" {
			remaining[entry]++
		}
	}
	for i, entry := range next {
		name := entry.tool
		if name == "" || name == ToolClassWrite {
			continue
		}
		if remaining[entry] > 0 {
			remaining[entry]--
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

func approvalRuleTools(rules []ApprovalRule) []retiredRuleEntry {
	entries := make([]retiredRuleEntry, len(rules))
	for i, rule := range rules {
		if rule.Category == ApprovalCategoryTool {
			entries[i] = retiredRuleEntry{tool: strings.TrimSpace(rule.Pattern), scope: strings.TrimSpace(string(rule.Effect))}
		}
	}
	return entries
}

func reviewRuleTools(rules []ContentReviewRule) []retiredRuleEntry {
	entries := make([]retiredRuleEntry, len(rules))
	for i, rule := range rules {
		entries[i] = retiredRuleEntry{tool: strings.TrimSpace(rule.Tool), scope: strings.TrimSpace(rule.Path)}
	}
	return entries
}
