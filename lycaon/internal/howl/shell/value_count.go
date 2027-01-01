package shell

import (
	"errors"
	"fmt"
	"slices"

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

// miscounted reads the lexer tokens of a statement that did not compile. It
// finds the first row of an INSERT with a column list whose length differs from
// that list. Of a SELECT with a star the length is unknown.
func miscounted(tokens []string) *ValueCountError {
	word := func(i int) string {
		if i < len(tokens) {
			return schema.Fold(tokens[i])
		}
		return ""
	}
	into := slices.IndexFunc(tokens, func(tok string) bool { return schema.Fold(tok) == "into" })
	if into < 0 || word(0) != "insert" && word(0) != "replace" {
		return nil
	}
	at := into + 2
	if word(at) == "." {
		at += 2
	}
	if word(at) != "(" {
		return nil
	}
	columns, at, _ := items(tokens, at+1)
	at++
	switch word(at) {
	case "values":
		for at++; word(at) == "("; at++ {
			var values int
			if values, at, _ = items(tokens, at+1); values != columns {
				return &ValueCountError{Columns: columns, Values: values}
			}
			if at++; word(at) != "," {
				break
			}
		}
	case "select":
		if values, _, star := items(tokens, at+1); !star && values != columns {
			return &ValueCountError{Columns: columns, Values: values}
		}
	}
	return nil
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
