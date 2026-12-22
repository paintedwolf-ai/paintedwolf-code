package recordrelations

import (
	"fmt"
	"strconv"
	"strings"
)

// ClassifiedWrite holds the resolved SQL write form, target relation, written
// columns, extracted literal values (for discriminator matching), and whether
// the statement carries a SQLite conflict clause.
type ClassifiedWrite struct {
	IsWrite           bool
	Relation          Name
	Form              WriteFormKind
	Columns           []string
	Values            map[string]any
	HasConflictClause bool
}

type sqlTokKind int

const (
	tokWord sqlTokKind = iota
	tokString
	tokIdent
	tokNumber
	tokPunct
)

type sqlTok struct {
	kind  sqlTokKind
	raw   string
	upper string
}

// ClassifyWriteSQL parses a single SQL statement to resolve its write form,
// target relation, written columns, and conflict clauses — accurately handling
// leading CTEs (WITH [RECURSIVE] ...), distinguishing conflict clauses
// (REPLACE INTO, INSERT/UPDATE OR <action>, ON CONFLICT) from scalar replace()
// calls, and extracting literal values for operation discriminator resolution.
func ClassifyWriteSQL(stmt string) (ClassifiedWrite, error) {
	toks, err := lexSQL(stmt)
	if err != nil {
		return ClassifiedWrite{}, err
	}
	if len(toks) == 0 {
		return ClassifiedWrite{}, nil
	}

	idx := 0
	if toks[idx].kind == tokWord && toks[idx].upper == "WITH" {
		next, err := skipWithClause(toks, idx)
		if err != nil {
			return ClassifiedWrite{}, err
		}
		idx = next
		if idx >= len(toks) {
			return ClassifiedWrite{}, nil
		}
	}

	if toks[idx].kind != tokWord {
		return ClassifiedWrite{}, nil
	}
	switch toks[idx].upper {
	case "INSERT":
		return classifyInsert(toks, idx, false)
	case "REPLACE":
		// Top-level REPLACE INTO is a conflict-clause shorthand; scalar replace()
		// cannot appear as the statement verb.
		return classifyInsert(toks, idx, true)
	case "UPDATE":
		return classifyUpdate(toks, idx)
	case "DELETE":
		return classifyDelete(toks, idx)
	default:
		return ClassifiedWrite{}, nil
	}
}

func skipWithClause(toks []sqlTok, start int) (int, error) {
	i := start + 1
	if i < len(toks) && toks[i].kind == tokWord && toks[i].upper == "RECURSIVE" {
		i++
	}
	for i < len(toks) {
		// CTE name
		if i >= len(toks) || (toks[i].kind != tokWord && toks[i].kind != tokIdent) {
			return 0, fmt.Errorf("malformed WITH clause: expected CTE name")
		}
		i++
		// Optional CTE column list: (col1, col2)
		if i < len(toks) && toks[i].kind == tokPunct && toks[i].raw == "(" {
			end, err := matchParen(toks, i)
			if err != nil {
				return 0, err
			}
			i = end + 1
		}
		if i >= len(toks) || toks[i].kind != tokWord || toks[i].upper != "AS" {
			return 0, fmt.Errorf("malformed WITH clause: expected AS")
		}
		i++
		// Optional NOT MATERIALIZED / MATERIALIZED
		if i < len(toks) && toks[i].kind == tokWord && toks[i].upper == "NOT" {
			i++
		}
		if i < len(toks) && toks[i].kind == tokWord && toks[i].upper == "MATERIALIZED" {
			i++
		}
		if i >= len(toks) || toks[i].kind != tokPunct || toks[i].raw != "(" {
			return 0, fmt.Errorf("malformed WITH clause: expected CTE query (")
		}
		end, err := matchParen(toks, i)
		if err != nil {
			return 0, err
		}
		i = end + 1
		if i < len(toks) && toks[i].kind == tokPunct && toks[i].raw == "," {
			i++
			continue
		}
		return i, nil
	}
	return i, nil
}

func classifyInsert(toks []sqlTok, start int, isReplaceVerb bool) (ClassifiedWrite, error) {
	out := ClassifiedWrite{
		IsWrite:           true,
		HasConflictClause: isReplaceVerb,
	}
	i := start + 1
	if !isReplaceVerb && i+1 < len(toks) && toks[i].kind == tokWord && toks[i].upper == "OR" {
		out.HasConflictClause = true
		i += 2 // skip OR <ABORT|FAIL|IGNORE|REPLACE|ROLLBACK>
	}
	if i < len(toks) && toks[i].kind == tokWord && toks[i].upper == "INTO" {
		i++
	}
	rel, next, err := parseTableName(toks, i)
	if err != nil {
		return ClassifiedWrite{}, err
	}
	out.Relation = Name(strings.ToLower(rel))
	i = next

	// Optional AS alias
	if i+1 < len(toks) && toks[i].kind == tokWord && toks[i].upper == "AS" {
		i += 2
	}

	// Optional column list: (c1, c2, ...)
	if i < len(toks) && toks[i].kind == tokPunct && toks[i].raw == "(" {
		end, err := matchParen(toks, i)
		if err != nil {
			return ClassifiedWrite{}, err
		}
		out.Columns = parseColumnList(toks[i+1 : end])
		i = end + 1
	}

	// Distinguish VALUES / DEFAULT VALUES vs SELECT / WITH ... SELECT
	if i < len(toks) && toks[i].kind == tokWord {
		switch toks[i].upper {
		case "SELECT", "WITH":
			out.Form = WriteFormInsertSelect
		case "VALUES":
			out.Form = WriteFormInsert
			out.Values = extractInsertLiteralValues(out.Columns, toks, i+1)
		case "DEFAULT":
			out.Form = WriteFormInsert
		default:
			out.Form = WriteFormInsert
		}
	} else {
		out.Form = WriteFormInsert
	}

	// Detect top-level ON CONFLICT (never scalar replace()).
	if hasTopLevelOnConflict(toks[i:]) {
		out.HasConflictClause = true
	}
	return out, nil
}

func classifyUpdate(toks []sqlTok, start int) (ClassifiedWrite, error) {
	out := ClassifiedWrite{
		IsWrite: true,
		Form:    WriteFormUpdate,
	}
	i := start + 1
	if i+1 < len(toks) && toks[i].kind == tokWord && toks[i].upper == "OR" {
		out.HasConflictClause = true
		i += 2
	}
	rel, next, err := parseTableName(toks, i)
	if err != nil {
		return ClassifiedWrite{}, err
	}
	out.Relation = Name(strings.ToLower(rel))
	i = next

	// Advance to SET at paren depth 0.
	for i < len(toks) && !(toks[i].kind == tokWord && toks[i].upper == "SET") {
		i++
	}
	if i >= len(toks) {
		return out, nil
	}
	i++ // skip SET

	vals := map[string]any{}
	depth := 0
	expectCol := true
	currentCol := ""
	for i < len(toks) {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.raw {
			case "(":
				depth++
				i++
				continue
			case ")":
				if depth > 0 {
					depth--
				}
				i++
				continue
			case ",":
				if depth == 0 {
					expectCol = true
					currentCol = ""
				}
				i++
				continue
			case ";":
				if depth == 0 {
					return out, nil
				}
			}
		}
		if depth == 0 && t.kind == tokWord {
			switch t.upper {
			case "FROM", "WHERE", "RETURNING", "ORDER", "LIMIT":
				if len(vals) > 0 {
					out.Values = vals
				}
				return out, nil
			}
		}
		if depth == 0 && expectCol {
			if t.kind == tokWord || t.kind == tokIdent {
				col := strings.ToLower(unquoteIdent(t.raw))
				out.Columns = append(out.Columns, col)
				currentCol = col
				expectCol = false
				// Capture simple literal assignment: col = 'lit' or col = 123
				if i+2 < len(toks) && toks[i+1].kind == tokPunct && toks[i+1].raw == "=" {
					rhs := toks[i+2]
					nextAfter := i + 3
					isSimpleEnd := nextAfter >= len(toks) ||
						(toks[nextAfter].kind == tokPunct && (toks[nextAfter].raw == "," || toks[nextAfter].raw == ";")) ||
						(toks[nextAfter].kind == tokWord && (toks[nextAfter].upper == "WHERE" || toks[nextAfter].upper == "FROM" || toks[nextAfter].upper == "RETURNING"))
					if isSimpleEnd {
						if v, ok := tokenLiteralValue(rhs); ok {
							vals[currentCol] = v
						}
					}
				}
			}
		}
		i++
	}
	if len(vals) > 0 {
		out.Values = vals
	}
	return out, nil
}

func classifyDelete(toks []sqlTok, start int) (ClassifiedWrite, error) {
	out := ClassifiedWrite{
		IsWrite: true,
		Form:    WriteFormDelete,
	}
	i := start + 1
	if i < len(toks) && toks[i].kind == tokWord && toks[i].upper == "FROM" {
		i++
	}
	rel, _, err := parseTableName(toks, i)
	if err != nil {
		return ClassifiedWrite{}, err
	}
	out.Relation = Name(strings.ToLower(rel))
	return out, nil
}

func parseTableName(toks []sqlTok, i int) (string, int, error) {
	if i >= len(toks) || (toks[i].kind != tokWord && toks[i].kind != tokIdent) {
		return "", i, fmt.Errorf("expected table name")
	}
	name := unquoteIdent(toks[i].raw)
	i++
	if i+1 < len(toks) && toks[i].kind == tokPunct && toks[i].raw == "." {
		if toks[i+1].kind != tokWord && toks[i+1].kind != tokIdent {
			return "", i, fmt.Errorf("expected table name after schema qualifier")
		}
		name = unquoteIdent(toks[i+1].raw)
		i += 2
	}
	return name, i, nil
}

func parseColumnList(toks []sqlTok) []string {
	var cols []string
	for _, t := range toks {
		if t.kind == tokWord || t.kind == tokIdent {
			cols = append(cols, strings.ToLower(unquoteIdent(t.raw)))
		}
	}
	return cols
}

func extractInsertLiteralValues(cols []string, toks []sqlTok, start int) map[string]any {
	if len(cols) == 0 || start >= len(toks) || toks[start].kind != tokPunct || toks[start].raw != "(" {
		return nil
	}
	end, err := matchParen(toks, start)
	if err != nil {
		return nil
	}
	// Split top-level comma-separated expressions inside VALUES (...).
	inner := toks[start+1 : end]
	var exprs [][]sqlTok
	depth := 0
	segStart := 0
	for i, t := range inner {
		if t.kind == tokPunct {
			switch t.raw {
			case "(":
				depth++
			case ")":
				if depth > 0 {
					depth--
				}
			case ",":
				if depth == 0 {
					exprs = append(exprs, inner[segStart:i])
					segStart = i + 1
				}
			}
		}
	}
	exprs = append(exprs, inner[segStart:])
	if len(exprs) != len(cols) {
		return nil
	}
	out := map[string]any{}
	for idx, expr := range exprs {
		if len(expr) == 1 {
			if v, ok := tokenLiteralValue(expr[0]); ok {
				out[cols[idx]] = v
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func tokenLiteralValue(t sqlTok) (any, bool) {
	switch t.kind {
	case tokString:
		return unquoteSQLString(t.raw), true
	case tokNumber:
		if n, err := strconv.ParseInt(t.raw, 10, 64); err == nil {
			return n, true
		}
		return nil, false
	case tokWord:
		if t.upper == "NULL" {
			return nil, true
		}
	}
	return nil, false
}

func hasTopLevelOnConflict(toks []sqlTok) bool {
	depth := 0
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.raw {
			case "(":
				depth++
			case ")":
				if depth > 0 {
					depth--
				}
			}
			continue
		}
		if depth == 0 && t.kind == tokWord && t.upper == "ON" {
			if i+1 < len(toks) && toks[i+1].kind == tokWord && toks[i+1].upper == "CONFLICT" {
				return true
			}
		}
	}
	return false
}

func matchParen(toks []sqlTok, openIdx int) (int, error) {
	depth := 0
	for i := openIdx; i < len(toks); i++ {
		if toks[i].kind == tokPunct {
			if toks[i].raw == "(" {
				depth++
			} else if toks[i].raw == ")" {
				depth--
				if depth == 0 {
					return i, nil
				}
			}
		}
	}
	return 0, fmt.Errorf("unterminated parenthesis in SQL statement")
}

func lexSQL(s string) ([]sqlTok, error) {
	var out []sqlTok
	n := len(s)
	for i := 0; i < n; {
		c := s[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' {
			i++
			continue
		}
		// Line comment --
		if c == '-' && i+1 < n && s[i+1] == '-' {
			i += 2
			for i < n && s[i] != '\n' {
				i++
			}
			continue
		}
		// Block comment /* ... */
		if c == '/' && i+1 < n && s[i+1] == '*' {
			i += 2
			closed := false
			for i+1 < n {
				if s[i] == '*' && s[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated block comment")
			}
			continue
		}
		// Single-quoted string
		if c == '\'' {
			start := i
			i++
			closed := false
			for i < n {
				if s[i] == '\'' {
					if i+1 < n && s[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated string literal")
			}
			out = append(out, sqlTok{kind: tokString, raw: s[start:i]})
			continue
		}
		// Quoted identifier "...", `...`, [...]
		if c == '"' || c == '`' || c == '[' {
			closeChar := c
			if c == '[' {
				closeChar = ']'
			}
			start := i
			i++
			closed := false
			for i < n {
				if s[i] == closeChar {
					if closeChar != ']' && i+1 < n && s[i+1] == closeChar {
						i += 2
						continue
					}
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated quoted identifier")
			}
			raw := s[start:i]
			out = append(out, sqlTok{kind: tokIdent, raw: raw, upper: strings.ToUpper(unquoteIdent(raw))})
			continue
		}
		// Number
		if c >= '0' && c <= '9' {
			start := i
			for i < n && ((s[i] >= '0' && s[i] <= '9') || s[i] == '.') {
				i++
			}
			out = append(out, sqlTok{kind: tokNumber, raw: s[start:i]})
			continue
		}
		// Word / identifier
		if isWordStart(c) {
			start := i
			for i < n && isWordPart(s[i]) {
				i++
			}
			raw := s[start:i]
			out = append(out, sqlTok{kind: tokWord, raw: raw, upper: strings.ToUpper(raw)})
			continue
		}
		// Punctuation
		out = append(out, sqlTok{kind: tokPunct, raw: s[i : i+1]})
		i++
	}
	return out, nil
}

func isWordStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

func isWordPart(c byte) bool {
	return isWordStart(c) || (c >= '0' && c <= '9') || c == '$'
}

func unquoteIdent(raw string) string {
	if len(raw) < 2 {
		return raw
	}
	switch raw[0] {
	case '"':
		return strings.ReplaceAll(raw[1:len(raw)-1], `""`, `"`)
	case '`':
		return strings.ReplaceAll(raw[1:len(raw)-1], "``", "`")
	case '[':
		return raw[1 : len(raw)-1]
	default:
		return raw
	}
}

func unquoteSQLString(raw string) string {
	if len(raw) < 2 || raw[0] != '\'' || raw[len(raw)-1] != '\'' {
		return raw
	}
	return strings.ReplaceAll(raw[1:len(raw)-1], "''", "'")
}
