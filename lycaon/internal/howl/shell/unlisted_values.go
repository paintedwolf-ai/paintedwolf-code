package shell

import (
	"database/sql"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/howl/internal/admit"
)

// noteUnlistedValues records the closed columns that alone left a completed
// statement without rows. The relation must stand once in the FROM of a plain
// SELECT, where a read that matches nothing leaves nothing to answer, and each
// value must come from a direct comparison against that column in the outer
// WHERE or JOIN ON clause.
func (s *session) noteUnlistedValues(p *admit.Plan) {
	found := s.records.UnlistedValues()
	if len(found) == 0 {
		return
	}
	shape := admit.ClassifySelect(p)
	if !shape.PlainSelect {
		return
	}
	params := bindParameterStrings(p.Tokens, s.arguments)
	for _, value := range found {
		table := shape.Tables[admit.Fold(value.Relation)]
		if table.Count != 1 || table.Nullable || table.Nested {
			continue
		}
		compared := comparedColumnValues(p.Tokens, params, value.Relation, value.Column)
		if slices.ContainsFunc(value.Values, func(v string) bool { return !compared[v] }) {
			continue
		}
		s.result.UnlistedValues = append(s.result.UnlistedValues, UnlistedValue{Relation: value.Relation, Column: value.Column, Allowed: value.Allowed})
	}
}

// bindParameterStrings maps token positions of SQLite parameter placeholders
// (?, ?N, :name, @name, $name) to their bound string value, following SQLite's
// left-to-right positional numbering across the statement.
func bindParameterStrings(toks []string, args []any) map[int]string {
	out := map[int]string{}
	if len(args) == 0 {
		return out
	}
	named := map[string]string{}
	positional := make([]any, 0, len(args))
	for _, arg := range args {
		if n, ok := arg.(sql.NamedArg); ok {
			if s, ok := n.Value.(string); ok {
				named[n.Name] = s
			}
			positional = append(positional, n.Value)
			continue
		}
		positional = append(positional, arg)
	}
	nextPos := 1
	for i, tok := range toks {
		if tok == "" {
			continue
		}
		switch tok[0] {
		case '?':
			idx := nextPos
			if len(tok) > 1 {
				n, err := strconv.Atoi(tok[1:])
				if err != nil || n < 1 {
					continue
				}
				idx = n
			}
			nextPos = idx + 1
			if idx-1 < len(positional) {
				if s, ok := positional[idx-1].(string); ok {
					out[i] = s
				}
			}
		case ':', '@', '$':
			name := tok[1:]
			if s, ok := named[name]; ok {
				out[i] = s
			} else if nextPos-1 < len(positional) {
				if s, ok := positional[nextPos-1].(string); ok {
					out[i] = s
				}
			}
			nextPos++
		}
	}
	return out
}

// comparedColumnValues collects every string literal or bound string parameter
// directly compared to relation.column in the outer SELECT's WHERE or JOIN ON
// clauses (=, ==, IS, or IN (...)). Computed expressions and values elsewhere
// in the statement are ignored.
func comparedColumnValues(toks []string, params map[int]string, relation, column string) map[string]bool {
	rel := admit.Fold(relation)
	col := admit.Fold(column)
	aliases, spans := outerAliasesAndPredicates(toks, rel)
	out := map[string]bool{}
	for _, sp := range spans {
		collectSpanComparisons(toks, sp[0], sp[1], params, aliases, col, out)
	}
	return out
}

// outerAliasesAndPredicates finds the outer FROM/JOIN qualifiers that name rel
// (always including rel itself) and the [start, end) token spans of the outer
// WHERE and JOIN ON clauses.
func outerAliasesAndPredicates(toks []string, rel string) (map[string]bool, [][2]int) {
	aliases := map[string]bool{rel: true}
	var spans [][2]int
	depth := 0
	fromStart, fromEnd := -1, len(toks)
	whereStart, whereEnd := -1, len(toks)
	for i := 0; i < len(toks); i++ {
		tok := toks[i]
		if tok == "(" {
			depth++
			continue
		}
		if tok == ")" {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		switch admit.Fold(tok) {
		case "from":
			if fromStart < 0 {
				fromStart = i + 1
			}
		case "where":
			if fromStart >= 0 && fromEnd == len(toks) {
				fromEnd = i
			}
			if whereStart < 0 {
				whereStart = i + 1
			}
		case "group", "having", "order", "limit", "window", "union", "intersect", "except", ";":
			if fromStart >= 0 && fromEnd == len(toks) {
				fromEnd = i
			}
			if whereStart >= 0 && whereEnd == len(toks) {
				whereEnd = i
			}
		}
	}
	if fromStart >= 0 {
		parseOuterFrom(toks, fromStart, fromEnd, rel, aliases, &spans)
	}
	if whereStart >= 0 && whereStart < whereEnd {
		spans = append(spans, [2]int{whereStart, whereEnd})
	}
	return aliases, spans
}

func parseOuterFrom(toks []string, start, end int, rel string, aliases map[string]bool, spans *[][2]int) {
	depth := 0
	expectTable := true
	for i := start; i < end; i++ {
		tok := toks[i]
		if tok == "(" {
			depth++
			continue
		}
		if tok == ")" {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		f := admit.Fold(tok)
		if f == "on" {
			onStart := i + 1
			onEnd := scanOnClauseEnd(toks, onStart, end)
			if onStart < onEnd {
				*spans = append(*spans, [2]int{onStart, onEnd})
			}
			i = onEnd - 1
			expectTable = false
			continue
		}
		if f == "using" && i+1 < end && toks[i+1] == "(" {
			i = skipBalanced(toks, i+1, end)
			expectTable = false
			continue
		}
		if f == "," || f == "join" {
			expectTable = true
			continue
		}
		if isJoinModifier(f) {
			continue
		}
		if !expectTable {
			continue
		}
		expectTable = false
		if tok == "(" {
			i = skipBalanced(toks, i, end)
			continue
		}
		tableName := unquoteFold(tok)
		if i+2 < end && toks[i+1] == "." {
			tableName = unquoteFold(toks[i+2])
			i += 2
		}
		if i+1 < end && toks[i+1] == "(" {
			i = skipBalanced(toks, i+1, end)
		}
		// Optional alias: [AS] <ident>
		next := i + 1
		if next < end && admit.Fold(toks[next]) == "as" {
			next++
			if next < end {
				if tableName == rel {
					aliases[unquoteFold(toks[next])] = true
				}
				i = next
			}
		} else if next < end && isTableAliasToken(toks[next]) {
			if tableName == rel {
				aliases[unquoteFold(toks[next])] = true
			}
			i = next
		}
	}
}

func scanOnClauseEnd(toks []string, start, end int) int {
	depth := 0
	for i := start; i < end; i++ {
		if toks[i] == "(" {
			depth++
			continue
		}
		if toks[i] == ")" {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 {
			continue
		}
		f := admit.Fold(toks[i])
		if f == "," || f == "join" || isJoinModifier(f) || f == "on" || f == "using" {
			return i
		}
	}
	return end
}

func skipBalanced(toks []string, open, end int) int {
	depth := 0
	for i := open; i < end; i++ {
		if toks[i] == "(" {
			depth++
		} else if toks[i] == ")" {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return end - 1
}

func isJoinModifier(f string) bool {
	switch f {
	case "inner", "left", "right", "full", "outer", "cross", "natural":
		return true
	}
	return false
}

func isTableAliasToken(tok string) bool {
	if tok == "" || tok == "," || tok == "(" || tok == ")" || tok == ";" {
		return false
	}
	switch admit.Fold(tok) {
	case "on", "using", "join", "inner", "left", "right", "full", "outer", "cross", "natural",
		"where", "group", "having", "order", "limit", "window", "union", "intersect", "except",
		"indexed", "not":
		return false
	}
	return true
}

func collectSpanComparisons(toks []string, start, end int, params map[int]string, aliases map[string]bool, col string, out map[string]bool) {
	for i := start; i < end; i++ {
		// Skip parenthesized subqueries (SELECT ... / WITH ...).
		if toks[i] == "(" && i+1 < end {
			nf := admit.Fold(toks[i+1])
			if nf == "select" || nf == "with" || nf == "values" {
				i = skipBalanced(toks, i, end)
				continue
			}
		}
		// Pattern 1: <colref> (= | == | IS) <val>  or  <colref> IN (<val>, ...)
		if colEnd, ok := matchColumnRef(toks, i, start, end, aliases, col); ok {
			if colEnd < end {
				op := admit.Fold(toks[colEnd])
				switch op {
				case "=", "==", "is":
					valIdx := colEnd + 1
					if v, ok := standaloneValue(toks, valIdx, start, end, params); ok {
						out[v] = true
						i = valIdx
						continue
					}
				case "in":
					if colEnd+1 < end && toks[colEnd+1] == "(" {
						closeIdx := skipBalanced(toks, colEnd+1, end)
						collectInListValues(toks, colEnd+2, closeIdx, params, out)
						i = closeIdx
						continue
					}
				}
			}
		}
		// Pattern 2: <val> (= | == | IS) <colref>
		if v, ok := standaloneValue(toks, i, start, end, params); ok && i+1 < end {
			op := admit.Fold(toks[i+1])
			if op == "=" || op == "==" || op == "is" {
				if colEnd, ok := matchColumnRef(toks, i+2, start, end, aliases, col); ok {
					if colEnd >= end || isComparisonBoundaryAfter(toks[colEnd]) {
						out[v] = true
						i = colEnd - 1
						continue
					}
				}
			}
		}
	}
}

// matchColumnRef matches either `col` or `alias.col` starting at idx, returning
// the index immediately after the reference. Rejects references embedded in a
// larger expression on the left or function calls on the right.
func matchColumnRef(toks []string, idx, start, end int, aliases map[string]bool, col string) (int, bool) {
	if idx < start || idx >= end {
		return 0, false
	}
	if idx > start && !isComparisonBoundaryBefore(toks[idx-1]) {
		return 0, false
	}
	colEnd := 0
	if idx+2 < end && toks[idx+1] == "." {
		if !aliases[unquoteFold(toks[idx])] || unquoteFold(toks[idx+2]) != col {
			return 0, false
		}
		colEnd = idx + 3
	} else {
		if unquoteFold(toks[idx]) != col {
			return 0, false
		}
		colEnd = idx + 1
	}
	if colEnd < end && (toks[colEnd] == "(" || toks[colEnd] == ".") {
		return 0, false
	}
	return colEnd, true
}

func standaloneValue(toks []string, idx, start, end int, params map[int]string) (string, bool) {
	if idx < start || idx >= end {
		return "", false
	}
	if idx > start && !isComparisonBoundaryBefore(toks[idx-1]) {
		return "", false
	}
	if idx+1 < end && !isComparisonBoundaryAfter(toks[idx+1]) {
		return "", false
	}
	return tokenStringValue(toks[idx], idx, params)
}

func collectInListValues(toks []string, start, end int, params map[int]string, out map[string]bool) {
	if start < end {
		f := admit.Fold(toks[start])
		if f == "select" || f == "with" || f == "values" {
			return
		}
	}
	depth := 0
	itemStart := start
	for i := start; i <= end; i++ {
		if i < end {
			if toks[i] == "(" {
				depth++
				continue
			}
			if toks[i] == ")" {
				if depth > 0 {
					depth--
				}
				continue
			}
			if depth != 0 || toks[i] != "," {
				continue
			}
		}
		if i == itemStart+1 {
			if v, ok := tokenStringValue(toks[itemStart], itemStart, params); ok {
				out[v] = true
			}
		}
		itemStart = i + 1
	}
}

func tokenStringValue(tok string, idx int, params map[int]string) (string, bool) {
	if len(tok) > 1 && tok[0] == '\'' && tok[len(tok)-1] == '\'' {
		return strings.ReplaceAll(tok[1:len(tok)-1], "''", "'"), true
	}
	v, ok := params[idx]
	return v, ok
}

func isComparisonBoundaryBefore(tok string) bool {
	switch admit.Fold(tok) {
	case "(", ",", "and", "or", "not", "where", "on", "=", "==", "is":
		return true
	}
	return false
}

func isComparisonBoundaryAfter(tok string) bool {
	switch admit.Fold(tok) {
	case ")", ",", ";", "and", "or", "=", "==", "is", "collate",
		"where", "group", "having", "order", "limit", "window", "union", "intersect", "except",
		"join", "inner", "left", "right", "full", "outer", "cross", "natural", "on", "using":
		return true
	}
	return false
}

func unquoteFold(tok string) string {
	if len(tok) >= 2 {
		switch {
		case tok[0] == '"' && tok[len(tok)-1] == '"':
			tok = strings.ReplaceAll(tok[1:len(tok)-1], `""`, `"`)
		case tok[0] == '`' && tok[len(tok)-1] == '`':
			tok = strings.ReplaceAll(tok[1:len(tok)-1], "``", "`")
		case tok[0] == '[' && tok[len(tok)-1] == ']':
			tok = tok[1 : len(tok)-1]
		}
	}
	return admit.Fold(tok)
}
