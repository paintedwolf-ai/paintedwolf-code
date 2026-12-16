package vocabulary

import (
	"regexp"
	"strings"
)

// deniedTerm is one exact denied id of the generated table.
type deniedTerm struct {
	Hint string
	// ArgumentHint replaces {argument} with the id's :argument suffix.
	ArgumentHint string
}

// deniedPattern is one anchored denied name pattern; Hint may expand captures.
type deniedPattern struct {
	Pattern *regexp.Regexp
	Hint    string
}

// IsForbidden reports whether name must never be registered (see docs/workflows.md).
func IsForbidden(name string) bool {
	_, ok := denial(ForbiddenPredicateRoot(name))
	return ok
}

// ReplacementHint returns the replacement for a denied id, or the declared
// default hint.
func ReplacementHint(name string) string {
	if hint, ok := denial(strings.TrimSpace(name)); ok && hint != "" {
		return hint
	}
	return defaultDenialHint
}

// denial returns the declared hint of a denied root and whether it is denied.
func denial(root string) (string, bool) {
	if root == "" {
		return "", false
	}
	if term, ok := deniedTerms[root]; ok {
		return term.Hint, true
	}
	for _, p := range deniedPatterns {
		match := p.Pattern.FindStringSubmatchIndex(root)
		if match == nil {
			continue
		}
		return string(p.Pattern.ExpandString(nil, p.Hint, root, match)), true
	}
	return "", false
}

// ForbiddenPredicateRoot returns the predicate id before an optional :suffix.
func ForbiddenPredicateRoot(id string) string {
	id = strings.TrimSpace(id)
	if i := strings.Index(id, ":"); i >= 0 {
		return id[:i]
	}
	return id
}

// ForbiddenPredicateReplacementHint returns a replacement hint for compose 422 responses.
func ForbiddenPredicateReplacementHint(id string) string {
	id = strings.TrimSpace(id)
	root := ForbiddenPredicateRoot(id)
	if !IsForbidden(root) {
		return ""
	}
	if term, ok := deniedTerms[root]; ok && term.ArgumentHint != "" && root != id {
		return strings.ReplaceAll(term.ArgumentHint, "{argument}", strings.TrimPrefix(id, root+":"))
	}
	return ReplacementHint(root)
}
