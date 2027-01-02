package shell

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
	"github.com/lycaon/lycaon/internal/howl/schema"
)

// ValueCountError reports an INSERT whose row does not have one value for each
// column that the statement names.
type ValueCountError struct {
	Columns, Values int
	// Row is the 1-based row number in VALUES that mismatched, or 0 for SELECT.
	Row int
	// FromSelect is true when the values come from a SELECT query, so only
	// counts are known.
	FromSelect bool
	// Pairs shows each named column paired in order with the beginning of its
	// value (plus missing columns or extra values) for the first mismatched row.
	Pairs string
}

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
	var redact func(string) string
	if s.in.Secrets != nil {
		redact = s.in.Secrets.Shown
	}
	count, named := miscounted(tokens, redact)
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
func miscounted(tokens []string, redact func(string) string) (count *ValueCountError, named string) {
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
	colEntries, end, _ := itemEntries(tokens, at+1)
	if end >= len(tokens) {
		return nil, ""
	}
	columns := len(colEntries)
	named = "SELECT " + strings.Join(tokens[at+1:end], " ") + " FROM " + strings.Join(tokens[into+1:at], " ") + " LIMIT 0"
	at = end + 1
	switch word(at) {
	case "values":
		rowNum := 0
		for at++; word(at) == "("; at++ {
			rowNum++
			valEntries, nextEnd, _ := itemEntries(tokens, at+1)
			at = nextEnd
			if len(valEntries) != columns {
				return &ValueCountError{
					Columns: columns,
					Values:  len(valEntries),
					Row:     rowNum,
					Pairs:   formatValuePairs(rowNum, colEntries, valEntries, redact),
				}, named
			}
			if at++; word(at) != "," {
				break
			}
		}
	case "select":
		valEntries, _, star := itemEntries(tokens, at+1)
		if !star && len(valEntries) != columns {
			return &ValueCountError{
				Columns:    columns,
				Values:     len(valEntries),
				FromSelect: true,
			}, named
		}
	}
	return nil, ""
}

// itemEntries splits the comma-separated list starting at from into each item's
// token slice. It returns where the list ends and whether an entry is a star.
func itemEntries(tokens []string, from int) (entries [][]string, end int, star bool) {
	depth := 0
	itemStart := from
	for end = from; end < len(tokens); end++ {
		switch tok := schema.Fold(tokens[end]); {
		case tok == "(":
			depth++
		case tok == ")" && depth > 0:
			depth--
		case depth > 0:
		case tok == ",":
			entries = append(entries, tokens[itemStart:end])
			itemStart = end + 1
		case tok == "*" && (end == from || slices.Contains([]string{",", ".", "distinct", "all"}, schema.Fold(tokens[end-1]))):
			star = true
		case slices.Contains([]string{")", ";", "from", "where", "group", "order", "limit", "union", "intersect", "except", "returning"}, tok):
			if end > from {
				entries = append(entries, tokens[itemStart:end])
			}
			return entries, end, star
		}
	}
	if end > from {
		entries = append(entries, tokens[itemStart:end])
	}
	return entries, end, star
}

func formatValuePairs(rowNum int, cols, vals [][]string, redact func(string) string) string {
	n := max(len(cols), len(vals))
	parts := make([]string, 0, n)
	for i := range n {
		switch {
		case i < len(cols) && i < len(vals):
			parts = append(parts, formatSQLTokens(cols[i], nil)+" = "+formatSQLTokens(vals[i], redact))
		case i < len(cols):
			parts = append(parts, formatSQLTokens(cols[i], nil)+" = (missing)")
		default:
			parts = append(parts, "(extra) = "+formatSQLTokens(vals[i], redact))
		}
	}
	return fmt.Sprintf("Row %d: %s", rowNum, strings.Join(parts, "; "))
}

func formatSQLTokens(tokens []string, redact func(string) string) string {
	var b strings.Builder
	for i, tok := range tokens {
		if i > 0 && tok != "(" && tok != ")" && tok != "," && tok != "." && tokens[i-1] != "(" && tokens[i-1] != "." {
			b.WriteByte(' ')
		}
		b.WriteString(tok)
	}
	raw := b.String()
	if redact != nil {
		raw = redact(raw)
	}
	s := strings.Join(strings.Fields(raw), " ")
	if utf8.RuneCountInString(s) > maxFaultText {
		runes := []rune(s)
		return string(runes[:maxFaultText]) + "…"
	}
	return s
}
