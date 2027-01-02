package shell

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// ValueCountError reports an INSERT whose row does not have one value for each
// column that the statement names.
type ValueCountError struct{ Columns, Values int }

func (e *ValueCountError) Error() string {
	return fmt.Sprintf("%d values for %d columns", e.Values, e.Columns)
}

// RowCounts returns the counts of a refused INSERT.
func RowCounts(err error) (*ValueCountError, bool) { return errors.AsType[*ValueCountError](err) }

// compile admits and prepares a statement. A row of the wrong length is the
// reason of a failure only when the caller can read the columns that the
// statement names.
func (s *workspaceStore) compile(ctx context.Context, text string, tokens []string) (*admit.Plan, error) {
	plan, err := s.policy.Compile(ctx, s.c, text, tokens)
	if err == nil {
		return plan, nil
	}
	failed := prepareError(tokens, err)
	if Kind(failed) != UnknownObject {
		return nil, failed
	}
	count, named := miscounted(tokens)
	if count == nil {
		return nil, failed
	}
	if _, unknown := s.policy.Compile(ctx, s.c, named, []string{"SELECT"}); unknown != nil {
		return nil, failed
	}
	return nil, classify(ValueCount, errors.Join(count, err))
}

// miscounted reads the lexer tokens of a statement that did not compile. It
// finds the first row of an INSERT with a column list whose length differs from
// that list, and returns a query of the columns that the list names. Of a SELECT
// with a star the length is unknown.
func miscounted(tokens []string) (count *ValueCountError, named string) {
	word := func(i int) string {
		if i < len(tokens) {
			return schema.Fold(tokens[i])
		}
		return ""
	}
	into := slices.IndexFunc(tokens, func(tok string) bool { return schema.Fold(tok) == "into" })
	if into < 0 || word(0) != "insert" && word(0) != "replace" {
		return nil, ""
	}
	at := into + 2
	if word(at) == "." {
		at += 2
	}
	if word(at) != "(" {
		return nil, ""
	}
	columns, end, _ := items(tokens, at+1)
	if end >= len(tokens) {
		return nil, ""
	}
	named = "SELECT " + strings.Join(tokens[at+1:end], " ") + " FROM " + strings.Join(tokens[into+1:at], " ") + " LIMIT 0"
	at = end
	at++
	switch word(at) {
	case "values":
		for at++; word(at) == "("; at++ {
			var values int
			if values, at, _ = items(tokens, at+1); values != columns {
				return &ValueCountError{Columns: columns, Values: values}, named
			}
			if at++; word(at) != "," {
				break
			}
		}
	case "select":
		if values, _, star := items(tokens, at+1); !star && values != columns {
			return &ValueCountError{Columns: columns, Values: values}, named
		}
	}
	return nil, ""
}

// items counts the entries of the comma-separated list that starts at from. It
// returns where the list ends and whether an entry is a star.
func items(tokens []string, from int) (count, end int, star bool) {
	depth := 0
	for end = from; end < len(tokens); end++ {
		switch tok := schema.Fold(tokens[end]); {
		case tok == "(":
			depth++
		case tok == ")" && depth > 0:
			depth--
		case depth > 0:
		case tok == ",":
			count++
		case tok == "*" && (end == from || slices.Contains([]string{",", ".", "distinct", "all"}, schema.Fold(tokens[end-1]))):
			star = true
		case slices.Contains([]string{")", ";", "from", "where", "group", "order", "limit", "union", "intersect", "except", "returning"}, tok):
			return count + min(1, end-from), end, star
		}
	}
	return count + min(1, end-from), end, star
}
