package settings

import (
	"slices"
	"time"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ReviewRules are the review rules that hold for a chat's attached folders.
type ReviewRules struct {
	rules  []boundReviewRule
	unread []UnreadReviewRules
}

// UnreadReviewRules are the rules of a folder whose review file cannot be read.
type UnreadReviewRules struct {
	Folder projectroot.RootRef
	// Detail names the file and what is wrong with it.
	Detail string
	files  PathRule
}

type boundReviewRule struct {
	path PathRule
	tool string
}

// RulesFor binds the review rules to a chat's attached folders. The device's
// rules and the primary folder's hold in every folder; another folder's hold
// for its own files.
func (s *ReviewStore) RulesFor(folders []projectroot.RootRef) ReviewRules {
	primary, err := projectroot.PrimaryRoot(folders)
	if err != nil {
		primary = projectroot.RootRef{}
	}
	var out ReviewRules
	bind := func(folder projectroot.RootRef, layers ReviewLayers, rule func(pattern string) PathRule) {
		if len(layers.Rejected) > 0 {
			out.unread = append(out.unread, UnreadReviewRules{Folder: folder, Detail: layers.Rejected[0].Detail, files: rule("**")})
			return
		}
		out.add(layers.Own.ReviewPaths, rule)
	}
	everywhere := func(pattern string) PathRule { return PathRuleEverywhere(pattern, folders) }
	layers := s.Layers(llm.SettingsScopeProject, primary.Path)
	for _, inherited := range layers.Inherited {
		out.add([]ContentReviewRule{inherited.Rule}, everywhere)
	}
	bind(primary, layers, everywhere)
	for _, folder := range folders {
		if folder.Path == primary.Path {
			continue
		}
		layers := s.Layers(llm.SettingsScopeProject, folder.Path)
		bind(folder, layers, func(pattern string) PathRule { return PathRuleIn(pattern, folder) })
	}
	return out
}

func (r *ReviewRules) add(rules []ContentReviewRule, bind func(pattern string) PathRule) {
	now := time.Now()
	for _, rule := range rules {
		if rule.DisabledUntil == nil || !rule.DisabledUntil.After(now) {
			r.rules = append(r.rules, boundReviewRule{path: bind(rule.Path), tool: rule.Tool})
		}
	}
}

// Empty reports that no rule, read or not, can cover any file.
func (r ReviewRules) Empty() bool { return len(r.rules) == 0 && len(r.unread) == 0 }

// Asks reports whether a rule covers a change by tool to the file at places.
func (r ReviewRules) Asks(tool string, places []projectroot.Place) bool {
	return slices.ContainsFunc(r.rules, func(rule boundReviewRule) bool {
		return (rule.tool == "" || ReviewNamesTool([]string{rule.tool}, tool)) && slices.ContainsFunc(places, rule.path.Covers)
	})
}

// Unread returns rules that may cover the file at places and cannot be read.
func (r ReviewRules) Unread(places []projectroot.Place) (UnreadReviewRules, bool) {
	for _, unread := range r.unread {
		if slices.ContainsFunc(places, unread.files.Covers) {
			return unread, true
		}
	}
	return UnreadReviewRules{}, false
}

// ReviewNamesTool reports whether tools covers a change that tool makes. Every
// change of a file is a write, whichever tool or program makes it.
func ReviewNamesTool(tools []string, tool string) bool {
	return slices.Contains(tools, tool) || slices.Contains(tools, toolcontract.ToolWrite)
}
