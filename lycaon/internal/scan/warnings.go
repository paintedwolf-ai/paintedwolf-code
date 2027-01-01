package scan

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// SummarizeWarnings groups diagnostics without losing their separate audit rows.
func SummarizeWarnings(warnings []api.ScanWarning) []api.ScanWarningSummary {
	type group struct {
		count int
		files map[string]bool
		rules map[string]bool
	}
	groups := map[api.ScanWarningKind]*group{}
	seen := map[api.ScanWarning]bool{}
	for _, warning := range warnings {
		if seen[warning] {
			continue
		}
		seen[warning] = true
		g := groups[warning.Kind]
		if g == nil {
			g = &group{files: map[string]bool{}, rules: map[string]bool{}}
			groups[warning.Kind] = g
		}
		g.count++
		if warning.File != "" {
			g.files[warning.File] = true
		}
		if warning.RuleID != "" {
			g.rules[warning.RuleID] = true
		}
	}
	var out []api.ScanWarningSummary
	for kind, g := range groups {
		out = append(out, api.ScanWarningSummary{Kind: kind, Count: g.count, Files: len(g.files), Rules: len(g.rules)})
	}
	slices.SortFunc(out, func(a, b api.ScanWarningSummary) int { return strings.Compare(string(a.Kind), string(b.Kind)) })
	return out
}
