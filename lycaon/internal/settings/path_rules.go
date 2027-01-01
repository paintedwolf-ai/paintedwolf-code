package settings

import (
	"context"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// pathRules binds a path rule to the folders of a call. The rule of a folder
// that is not among them holds nowhere.
func (r ApprovalRule) pathRules(folders []pathrule.Folder) []pathrule.Rule {
	if r.Source.Folder == "" {
		return pathrule.For(r.Pattern, folders)
	}
	at := slices.IndexFunc(folders, func(folder pathrule.Folder) bool { return !folder.Area && folder.ID == r.Source.Folder })
	if at < 0 {
		return nil
	}
	return pathrule.In(r.Pattern, folders, at)
}

// RulesForPath returns the path rules that decide about path for a call: those
// that deny it, or every one that asks. The device's rules come before the
// project's, and the most specific pattern of each comes first.
func (g *RuleApprovalGate) RulesForPath(ctx context.Context, scope hitl.ActionScope, path string) (asking, denying []hitl.ApprovalRuleMatch, err error) {
	if g == nil || g.store == nil {
		return nil, nil, nil
	}
	settingsScope, ref := approvalScopeRef(hitl.ProposedAction{Scope: scope})
	layers := EffectiveApprovalRuleLayers(ctx, g.store, g.sources.ApprovalRules, settingsScope, ref)
	asks, denies := rulesForPath(layers, ruleFolders(scope), path)
	return approvalRuleMatches(asks, ""), approvalRuleMatches(denies, ""), nil
}

func rulesForPath(layers ApprovalRuleLayers, folders []pathrule.Folder, path string) (asks, denies []ApprovalRule) {
	places := pathrule.PlacesOf(path)
	for _, rules := range [][]ApprovalRule{layers.Device, layers.Project} {
		var matches []ApprovalRule
		for _, rule := range rules {
			if rule.Category == ApprovalCategoryPath && slices.ContainsFunc(places, pathrule.Bind(rule.pathRules(folders)).Covers) {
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
		for _, rule := range matches {
			if rule.Effect == ApprovalEffectDeny {
				denies = append(denies, rule)
			} else {
				asks = append(asks, rule)
			}
		}
	}
	if len(denies) > 0 {
		return nil, denies
	}
	return asks, nil
}

// ruleFolders are the folders that the path rules of an action are read from.
func ruleFolders(scope hitl.ActionScope) []pathrule.Folder {
	return pathrule.FoldersIn(scope.Folders, scope.ProjectDir)
}

// projectRef names the project whose settings hold for an action.
func projectRef(scope hitl.ActionScope) ProjectRef {
	ref := ProjectRef{ID: scope.ProjectID, Dir: scope.ProjectDir}
	for _, folder := range scope.Folders {
		if !folder.Area {
			ref.Folders = append(ref.Folders, projectroot.RootRef{ID: folder.ID, Label: folder.Label, Path: folder.Project, IsPrimary: folder.Primary})
		}
	}
	return ref
}

// placesOfFile are the absolute places of the action's i-th file: where it
// leads, and the entry it names, which can be a link.
func placesOfFile(action hitl.ProposedAction, i int) []string {
	inv := action.Invocation
	folders := ruleFolders(action.Scope)
	var out []string
	add := func(place string) {
		if filepath.IsAbs(place) && !slices.Contains(out, place) {
			out = append(out, place)
		}
	}
	file := inv.Files[i]
	if len(inv.ResolvedFiles) == len(inv.Files) {
		add(inv.ResolvedFiles[i])
	}
	switch {
	case len(inv.EntryFiles) == len(inv.Files) && inv.EntryFiles[i] != "":
		add(inv.EntryFiles[i])
	case strings.TrimSpace(file) == "" || filepath.IsAbs(file):
		add(file)
	case len(folders) > 0 && !folders[0].Area:
		add(filepath.Join(folders[0].Here, file))
	default:
		// An action without a folder still has the entry's name and its
		// parents, which a pattern can cover anywhere.
		add(filepath.Join("/", file))
	}
	return out
}

// coveredPlace is the place at which a pattern covers the action's i-th file,
// or "".
func coveredPlace(bound pathrule.Bound, action hitl.ProposedAction, i int) string {
	places := placesOfFile(action, i)
	targets := action.FileTargets()
	reads := i < len(targets) && !targets[i].Write
	for _, place := range places {
		if slices.ContainsFunc(pathrule.PlacesOf(place), bound.Covers) || coversContents(bound, place) || len(bound) > 0 && reads && gitrepo.IsStoredObject(place) {
			return place
		}
	}
	return ""
}

// coversContents reports a folder that the pattern covers every file of.
func coversContents(bound pathrule.Bound, place string) bool {
	return bound.CoversFolder(place) && isFolder("", place)
}

// coversFound reports whether the pattern covers a file that a call came to.
// The host cannot tell which files the contents in a repository's storage
// belong to, so every rule covers those.
func coversFound(bound pathrule.Bound, file hitl.FoundFile) bool {
	if len(bound) == 0 {
		return false
	}
	entry := foundEntry(file)
	return bound.Covers(file.Path) || entry != file.Path && bound.Covers(entry) ||
		file.Folder && bound.CoversFolder(file.Path) || gitrepo.IsStoredObject(entry) || gitrepo.IsStoredObject(file.Path)
}

func foundEntry(file hitl.FoundFile) string {
	if file.Entry != "" {
		return file.Entry
	}
	return file.Path
}

// coveredLink is the link that the action's i-th file names, where the pattern
// covers the link's own name.
func coveredLink(bound pathrule.Bound, action hitl.ProposedAction, i int) string {
	inv := action.Invocation
	if len(inv.ResolvedFiles) != len(inv.Files) {
		return ""
	}
	named := inv.Files[i]
	if len(inv.EntryFiles) == len(inv.Files) && inv.EntryFiles[i] != "" {
		named = inv.EntryFiles[i]
	}
	if link := pathgrant.NamedLink(named, inv.ResolvedFiles[i]); link != "" && (bound.Covers(link) || coversContents(bound, link)) {
		return link
	}
	return ""
}

func pathRuleCoversAction(rule ApprovalRule, action hitl.ProposedAction) bool {
	return coveredFile(rule, action) != ""
}

// coveredFile is the first file of the action that a path rule covers.
func coveredFile(rule ApprovalRule, action hitl.ProposedAction) string {
	if rule.Category != ApprovalCategoryPath {
		return ""
	}
	bound := pathrule.Bind(rule.pathRules(ruleFolders(action.Scope)))
	for i := range action.Invocation.Files {
		if place := coveredPlace(bound, action, i); place != "" {
			return place
		}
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
	folders := ruleFolders(scope)
	var out []pathrule.Rule
	for _, rule := range slices.Concat(layers.Device, layers.Project) {
		if rule.Category != ApprovalCategoryPath || rule.Effect == ApprovalEffectAsk && !asks {
			continue
		}
		for _, held := range rule.pathRules(folders) {
			held.Asks = rule.Effect == ApprovalEffectAsk
			out = append(out, held)
		}
	}
	return out
}
