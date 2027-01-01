package secretmatch

import (
	"context"
	"errors"
	"strings"
)

var errUnquotable = errors.New("a managed secret in the file is not valid text")

// FileQuoter gives a text that holds a managed secret the spelling that every
// later screen of a structured file finds, and any other text "". It is nil
// when the context has no managed secret.
func (m *Matcher) FileQuoter(ctx context.Context) func(text string) (string, error) {
	if m == nil {
		return nil
	}
	var protected []string
	for _, v := range collectHarvestValues(ctx, m) {
		if !IsManagedRule(v.RuleID) {
			continue
		}
		for i, source := range needleSources(v.Secret, MinNeedleRunes(v.NonDisclosable)) {
			// A line without escapes is found in any spelling.
			if quoted, ok := QuotedLine(source); i == 0 || !ok || quoted != `"`+source+`"` {
				protected = append(protected, source)
			}
		}
	}
	if len(protected) == 0 {
		return nil
	}
	return func(text string) (string, error) {
		for _, source := range protected {
			if !strings.Contains(text, source) {
				continue
			}
			quoted, ok := QuotedLine(text)
			if !ok {
				return "", errUnquotable
			}
			return quoted, nil
		}
		return "", nil
	}
}
