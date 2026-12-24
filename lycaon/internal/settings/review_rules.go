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
	rules []boundReviewRule
}

type boundReviewRule struct {
	path PathRule
	tool string
	// unread stands for the rules of a file that cannot be read.
	unread bool
}

// ReviewAnswer says whether review rules ask about a file.
type ReviewAnswer string

const (
	ReviewNotAsked ReviewAnswer = ""
	ReviewAsked    ReviewAnswer = "asked"
	// ReviewUnread asks because the rules that may cover the file cannot be read.
	ReviewUnread ReviewAnswer = "unread"
)

// RulesFor binds the review rules to a chat's attached folders. The device's
// rules and the primary folder's hold in every folder; another folder's hold
// for its own files.
func (s *ReviewStore) RulesFor(folders []projectroot.RootRef) ReviewRules {
	primaryDir := ""
	if primary, err := projectroot.PrimaryRoot(folders); err == nil {
		primaryDir = primary.Path
	}
	var out ReviewRules
	bind := func(layers ReviewLayers, rules []ContentReviewRule, rule func(pattern string) PathRule) {
		if len(layers.Rejected) > 0 {
			out.rules = append(out.rules, boundReviewRule{path: rule("**"), unread: true})
			return
		}
		out.add(rules, rule)
	}
	everywhere := func(pattern string) PathRule { return PathRuleEverywhere(pattern, folders) }
	layers := s.Layers(llm.SettingsScopeProject, primaryDir)
	for _, inherited := range layers.Inherited {
		out.add([]ContentReviewRule{inherited.Rule}, everywhere)
	}
	bind(layers, layers.Own.ReviewPaths, everywhere)
	for _, folder := range folders {
		if folder.Path == primaryDir {
			continue
		}
		layers := s.Layers(llm.SettingsScopeProject, folder.Path)
		bind(layers, layers.Own.ReviewPaths, func(pattern string) PathRule { return PathRuleIn(pattern, folder) })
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

// Empty reports that no rule can ask about any file.
func (r ReviewRules) Empty() bool { return len(r.rules) == 0 }

// Asks reports whether a rule covers a change by tool to the file at places.
func (r ReviewRules) Asks(tool string, places []projectroot.Place) ReviewAnswer {
	answer := ReviewNotAsked
	for _, rule := range r.rules {
		if rule.tool != "" && !ReviewNamesTool([]string{rule.tool}, tool) || !slices.ContainsFunc(places, rule.path.Covers) {
			continue
		}
		if !rule.unread {
			return ReviewAsked
		}
		answer = ReviewUnread
	}
	return answer
}

// ReviewNamesTool reports whether tools covers a change that tool makes. Every
// change of a file is a write, whichever tool or program makes it.
func ReviewNamesTool(tools []string, tool string) bool {
	return slices.Contains(tools, tool) || slices.Contains(tools, toolcontract.ToolWrite)
}
