package sandbox

import (
	"context"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ScopeTokens carries ToolContext-sourced values for scope glob template substitution.
type ScopeTokens struct {
	Self string
	Job  string
}

// Scope template tokens substituted from ToolContext before glob matching.
const (
	scopeTokenSelf = "{self}"
	scopeTokenJob  = "{job}"
)

// ValidScopeTokenValue reports whether v is safe to substitute into a scope glob.
func ValidScopeTokenValue(v string) bool {
	if !utf8.ValidString(v) || strings.TrimSpace(v) != v || v == "" || v == "." || v == ".." {
		return false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return false
		}
		switch r {
		case '/', '\\', '*', '?', '[', ']':
			return false
		}
	}
	return true
}

// SubstituteScopeGlobs expands {self}/{job} tokens in patterns. Patterns whose
// tokens fail validation are dropped rather than substituted.
func SubstituteScopeGlobs(patterns []string, tokens ScopeTokens) []string {
	if len(patterns) == 0 {
		return nil
	}
	out := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		if resolved, ok := substituteScopeGlob(pattern, tokens); ok {
			out = append(out, resolved)
		}
	}
	return out
}

func substituteScopeGlob(pattern string, tokens ScopeTokens) (string, bool) {
	self, job := strings.Contains(pattern, scopeTokenSelf), strings.Contains(pattern, scopeTokenJob)
	if self && !ValidScopeTokenValue(tokens.Self) || job && !ValidScopeTokenValue(tokens.Job) {
		return "", false
	}
	// A replacement is one literal segment. Never scan it for a second token.
	switch {
	case self && job:
		return strings.NewReplacer(scopeTokenSelf, tokens.Self, scopeTokenJob, tokens.Job).Replace(pattern), true
	case self:
		return strings.ReplaceAll(pattern, scopeTokenSelf, tokens.Self), true
	case job:
		return strings.ReplaceAll(pattern, scopeTokenJob, tokens.Job), true
	default:
		return pattern, true
	}
}

// resolvedScope distinguishes an unrestricted declaration from a configured
// rule set with no usable patterns after invocation token substitution.
type resolvedScope struct {
	configured bool
	patterns   []string
	folders    BranchFolders
}

// ScopeSet reports whether a profile's declared globs limit paths. A profile
// that declares none reaches every project path.
func ScopeSet(declared []string) bool { return len(declared) != 0 }

func resolveScope(ctx context.Context, declared []string) resolvedScope {
	return resolvedScope{
		configured: ScopeSet(declared),
		patterns:   SubstituteScopeGlobs(declared, ScopeTokensFromContext(ctx)),
		folders:    branchFoldersFromContext(ctx),
	}
}

func (s resolvedScope) allows(rel string) bool {
	return !s.configured || matchesScopeGlob(s.patterns, s.folders.within(rel))
}
