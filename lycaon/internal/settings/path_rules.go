package settings

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathrule"
)

// EvaluatePathRules returns the path rules that decide about path in the call's
// folders: one that denies, or every one that asks. The device's rules come
// before the project's, and the most specific pattern of each comes first.
func EvaluatePathRules(layers ApprovalRuleLayers, folders []pathrule.Folder, path string) []ApprovalRule {
	var asks []ApprovalRule
	for _, rules := range [][]ApprovalRule{layers.Device, layers.Project} {
		var matches []ApprovalRule
		for _, rule := range rules {
			if rule.Category == ApprovalCategoryPath && pathrule.Covers(rule.Pattern, folders, path) {
				matches = append(matches, rule)
			}
		}
		slices.SortStableFunc(matches, func(a, b ApprovalRule) int {
			switch {
			case rulePrecedenceLess(b, a):
				return -1
			case rulePrecedenceLess(a, b):
				return 1
			}
			return 0
		})
		if len(matches) > 0 && matches[0].Effect == ApprovalEffectDeny {
			return matches[:1]
		}
		asks = append(asks, matches...)
	}
	return asks
}

// actionFiles are the absolute places of an action's files: where each one
// leads, and the entry it names, which can be a link.
func actionFiles(action hitl.ProposedAction) []string {
	inv := action.Invocation
	folders := pathrule.FoldersIn(action.Scope.Folders, action.Scope.ProjectDir)
	var out []string
	add := func(place string) {
		if filepath.IsAbs(place) && !slices.Contains(out, place) {
			out = append(out, place)
		}
	}
	for i, file := range inv.Files {
		if len(inv.ResolvedFiles) == len(inv.Files) {
			add(inv.ResolvedFiles[i])
		}
		switch {
		case len(inv.EntryFiles) == len(inv.Files) && inv.EntryFiles[i] != "":
			add(inv.EntryFiles[i])
		case strings.TrimSpace(file) == "" || filepath.IsAbs(file):
			add(file)
		case len(folders) > 0:
			add(filepath.Join(folders[0].Here, file))
		default:
			// An action without a folder still has the entry's name and its
			// parents, which a pattern can cover anywhere.
			add(filepath.Join("/", file))
		}
	}
	return out
}

func pathRuleCoversAction(rule ApprovalRule, action hitl.ProposedAction) bool {
	return coveredFile(rule, action) != ""
}

// coveredFile is the first file of the action that a path rule covers.
func coveredFile(rule ApprovalRule, action hitl.ProposedAction) string {
	if rule.Category != ApprovalCategoryPath {
		return ""
	}
	folders := pathrule.FoldersIn(action.Scope.Folders, action.Scope.ProjectDir)
	files := actionFiles(action)
	if i := slices.IndexFunc(files, func(path string) bool { return pathrule.Covers(rule.Pattern, folders, path) }); i >= 0 {
		return files[i]
	}
	return ""
}

// PathRules are the path rules that hold for the programs of an action. Ask
// rules are left out while approvals are off, since nothing would ask.
func (g *RuleApprovalGate) PathRules(ctx context.Context, scope hitl.ActionScope) []pathrule.Rule {
	if g == nil || g.store == nil {
		return nil
	}
	action := hitl.ProposedAction{Scope: scope}
	settingsScope, ref := approvalScopeRef(action)
	layers := EffectiveApprovalRuleLayers(ctx, g.store, g.sources.ApprovalRules, settingsScope, ref)
	asks := !promptsDisabled(g.store.EffectiveConfig(ref))
	folders := pathrule.FoldersIn(scope.Folders, scope.ProjectDir)
	var out []pathrule.Rule
	for _, rule := range slices.Concat(layers.Device, layers.Project) {
		if rule.Category != ApprovalCategoryPath || rule.Effect == ApprovalEffectAsk && !asks {
			continue
		}
		for _, held := range pathrule.For(rule.Pattern, folders) {
			held.Asks = rule.Effect == ApprovalEffectAsk
			out = append(out, held)
		}
	}
	return out
}
