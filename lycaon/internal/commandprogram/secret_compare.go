package commandprogram

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// SecretComparison answers match for texts that name secrets: after the
// approval, match gets the texts with the values in them, and only its answer
// comes back.
type SecretComparison func(ctx context.Context, texts []string, match func([]string) (bool, error)) (bool, error)

// equalText reports whether lhs is equal to rhs. Unquoted characters of rhs
// may form a pattern when patterns is set; a secret is compared whole only, so
// a pattern written beside it has no answer.
func (r PredicateRuntime) equalText(ctx context.Context, lhs string, rhs PredicateValue, patterns bool) (bool, error) {
	match := func(lhs string, rhs PredicateValue) (bool, error) {
		if patterns {
			return r.Patterns.MatchPredicate(ctx, "glob", lhs, rhs)
		}
		right, err := r.text(rhs)
		return lhs == right, err
	}
	marked := HoldsSecretMark(lhs)
	for _, fragment := range rhs {
		marked = marked || HoldsSecretMark(fragment.Value)
	}
	if !marked {
		return match(lhs, rhs)
	}
	if patterns {
		if anyText(rhs) {
			return true, nil
		}
		for _, fragment := range rhs {
			// An unquoted variable may hold a pattern too, but not the mark itself.
			if !fragment.Quoted && globSyntax(fragment.Value) {
				return false, opaqueSecretError(toolcontract.SourceSpan{}, "", "pattern")
			}
		}
	}
	if r.Secrets == nil {
		return false, opaqueSecretError(toolcontract.SourceSpan{}, "", "compare")
	}
	texts := []string{r.Marks.Public(lhs)}
	for _, fragment := range rhs {
		texts = append(texts, r.Marks.Public(fragment.Value))
	}
	return r.Secrets(ctx, texts, func(values []string) (bool, error) {
		right := make(PredicateValue, len(rhs))
		for i, fragment := range rhs {
			right[i] = PredicateFragment{Value: values[i+1], Quoted: fragment.Quoted}
		}
		return match(values[0], right)
	})
}

// anyText reports a pattern that every text matches.
func anyText(pattern PredicateValue) bool {
	for _, fragment := range pattern {
		if fragment.Quoted && fragment.Value != "" || strings.Trim(fragment.Value, "*") != "" {
			return false
		}
	}
	return len(pattern) > 0
}

func globSyntax(text string) bool {
	for i := 0; i < len(text); i++ {
		switch text[i] {
		case '\\':
			i++
		case '*', '?', '[', '(':
			return true
		}
	}
	return false
}

// statesPattern reports whether the program writes pattern characters in word,
// other than a lone * that every text matches.
func statesPattern(word commandsurface.DeferredWord) bool {
	for _, part := range word.Parts {
		literal, ok := part.(commandsurface.LiteralPart)
		if ok && globSyntax(literal.Value) && (len(word.Parts) > 1 || strings.Trim(literal.Value, "*") != "") {
			return true
		}
	}
	return false
}
