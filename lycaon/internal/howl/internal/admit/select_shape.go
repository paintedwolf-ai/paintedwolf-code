package admit

import "slices"

// TableRef summarizes how a table appears in a statement's FROM/JOIN clauses.
type TableRef struct {
	Count    int
	Nullable bool
}

// SelectShape classifies whether a statement is a plain SELECT eligible for
// row-level evidence credit, and tracks table occurrences and outer-join
// nullability.
type SelectShape struct {
	PlainSelect bool
	Aggregated  bool
	Tables      map[string]TableRef
}

var aggregateFunctions = []string{
	"avg",
	"count",
	"group_concat",
	"json_group_array",
	"json_group_object",
	"max",
	"min",
	"string_agg",
	"sum",
	"total",
}

// ClassifySelect inspects p's SQLite-lexed tokens to decide whether p is a
// plain SELECT without aggregates, DISTINCT, windows, compounds, or GROUP BY,
// and records every table reference count and outer-join nullability.
func ClassifySelect(p *Plan) SelectShape {
	shape := SelectShape{Tables: map[string]TableRef{}}
	if p == nil || p.Explain != 0 || len(p.Writes) > 0 || len(p.Tokens) == 0 {
		return shape
	}
	toks := p.Tokens
	if len(toks) > 0 && toks[len(toks)-1] == ";" {
		toks = toks[:len(toks)-1]
	}
	if len(toks) == 0 {
		return shape
	}
	first := Fold(toks[0])
	if first != "select" {
		// Still scan table references in CTEs/other queries for diagnostics.
		scanSubqueryTables(toks, shape.Tables)
		return shape
	}

	shape.PlainSelect = true
	if len(toks) > 1 && Fold(toks[1]) == "distinct" {
		shape.PlainSelect = false
		shape.Aggregated = true
	}

	depth := 0
	inSelectList := true
	for i := 1; i < len(toks); i++ {
		tok := toks[i]
		f := Fold(tok)
		switch tok {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if inSelectList && f == "over" {
			shape.PlainSelect = false
			shape.Aggregated = true
		}
		if inSelectList && i+1 < len(toks) && toks[i+1] == "(" && slices.Contains(aggregateFunctions, f) {
			shape.PlainSelect = false
			shape.Aggregated = true
		}
		if depth != 0 {
			continue
		}
		switch f {
		case "from":
			inSelectList = false
		case "where", "order", "limit":
			inSelectList = false
		case "group", "having", "window", "union", "intersect", "except":
			inSelectList = false
			shape.PlainSelect = false
			shape.Aggregated = true
		}
	}

	scanSelectTables(toks, shape.Tables)
	return shape
}

func scanSubqueryTables(toks []string, tables map[string]TableRef) {
	for i := 0; i < len(toks); i++ {
		if Fold(toks[i]) == "from" {
			i = parseFromClause(toks, i+1, tables, false)
		}
	}
}

func scanSelectTables(toks []string, tables map[string]TableRef) {
	depth := 0
	for i := 0; i < len(toks); i++ {
		switch toks[i] {
		case "(":
			depth++
			continue
		case ")":
			if depth > 0 {
				depth--
			}
			continue
		}
		if Fold(toks[i]) == "from" {
			i = parseFromClause(toks, i+1, tables, false)
		}
	}
}

// parseFromClause scans one FROM clause starting after the FROM keyword and
// returns the index of the last consumed token.
func parseFromClause(toks []string, start int, tables map[string]TableRef, parentNullable bool) int {
	var leftTables []string
	nextNullable := parentNullable
	i := start
	for i < len(toks) {
		if isFromTerminator(toks[i]) {
			return i - 1
		}
		factorTables, next := parseTableFactor(toks, i, tables, nextNullable)
		leftTables = append(leftTables, factorTables...)
		i = next

		for i < len(toks) {
			if isFromTerminator(toks[i]) {
				return i - 1
			}
			f := Fold(toks[i])
			if f == "on" {
				i = skipJoinExpr(toks, i+1, tables)
				continue
			}
			if f == "using" && i+1 < len(toks) && toks[i+1] == "(" {
				i = matchingParen(toks, i+1) + 1
				continue
			}
			break
		}
		if i >= len(toks) || isFromTerminator(toks[i]) {
			return i - 1
		}

		leftNullable, rightNullable, nextIdx, ok := parseJoinOp(toks, i)
		if !ok {
			return i - 1
		}
		if leftNullable {
			for _, name := range leftTables {
				ref := tables[name]
				ref.Nullable = true
				tables[name] = ref
			}
		}
		nextNullable = parentNullable || rightNullable
		i = nextIdx
	}
	return len(toks) - 1
}

func parseTableFactor(toks []string, i int, tables map[string]TableRef, nullable bool) ([]string, int) {
	if i >= len(toks) {
		return nil, i
	}
	if toks[i] == "(" {
		end := matchingParen(toks, i)
		inner := toks[i+1 : end]
		var found []string
		if len(inner) > 0 && (Fold(inner[0]) == "select" || Fold(inner[0]) == "with" || Fold(inner[0]) == "values") {
			// Subquery in FROM: count any tables inside it.
			before := snapshotCounts(tables)
			scanSubqueryTables(inner, tables)
			for name, ref := range tables {
				if ref.Count > before[name] {
					if nullable {
						ref.Nullable = true
						tables[name] = ref
					}
					found = append(found, name)
				}
			}
		} else {
			// Parenthesized join group.
			before := snapshotCounts(tables)
			parseFromClause(inner, 0, tables, nullable)
			for name, ref := range tables {
				if ref.Count > before[name] {
					if nullable {
						ref.Nullable = true
						tables[name] = ref
					}
					found = append(found, name)
				}
			}
		}
		i = end + 1
		i = skipAliasAndIndexHint(toks, i)
		return found, i
	}

	// [schema .] table_name [(args)] [[AS] alias] [INDEXED BY idx | NOT INDEXED]
	nameTok := toks[i]
	i++
	if i+1 < len(toks) && toks[i] == "." {
		nameTok = toks[i+1]
		i += 2
	}
	name := Identifier(nameTok)
	if name != "" {
		ref := tables[name]
		ref.Count++
		if nullable {
			ref.Nullable = true
		}
		tables[name] = ref
	}
	if i < len(toks) && toks[i] == "(" {
		end := matchingParen(toks, i)
		// Table-valued function arguments may contain subqueries.
		scanSubqueryTables(toks[i+1:end], tables)
		i = end + 1
	}
	i = skipAliasAndIndexHint(toks, i)
	if name == "" {
		return nil, i
	}
	return []string{name}, i
}

func skipAliasAndIndexHint(toks []string, i int) int {
	if i < len(toks) && Fold(toks[i]) == "as" {
		i += 2
	} else if i < len(toks) && !isJoinOrClauseKeyword(toks[i]) && toks[i] != "," && toks[i] != ")" && toks[i] != ";" {
		i++
	}
	if i+2 < len(toks) && Fold(toks[i]) == "indexed" && Fold(toks[i+1]) == "by" {
		i += 3
	} else if i+1 < len(toks) && Fold(toks[i]) == "not" && Fold(toks[i+1]) == "indexed" {
		i += 2
	}
	return i
}

func parseJoinOp(toks []string, i int) (leftNullable, rightNullable bool, next int, ok bool) {
	if i >= len(toks) {
		return false, false, i, false
	}
	if toks[i] == "," {
		return false, false, i + 1, true
	}
	j := i
	if Fold(toks[j]) == "natural" {
		j++
	}
	if j >= len(toks) {
		return false, false, i, false
	}
	switch Fold(toks[j]) {
	case "left":
		rightNullable = true
		j++
		if j < len(toks) && Fold(toks[j]) == "outer" {
			j++
		}
	case "right":
		leftNullable = true
		j++
		if j < len(toks) && Fold(toks[j]) == "outer" {
			j++
		}
	case "full":
		leftNullable = true
		rightNullable = true
		j++
		if j < len(toks) && Fold(toks[j]) == "outer" {
			j++
		}
	case "inner", "cross":
		j++
	}
	if j < len(toks) && Fold(toks[j]) == "join" {
		return leftNullable, rightNullable, j + 1, true
	}
	return false, false, i, false
}

func skipJoinExpr(toks []string, i int, tables map[string]TableRef) int {
	depth := 0
	for i < len(toks) {
		tok := toks[i]
		if tok == "(" {
			depth++
			i++
			continue
		}
		if tok == ")" {
			if depth == 0 {
				return i
			}
			depth--
			i++
			continue
		}
		if depth == 0 && (isFromTerminator(tok) || tok == "," || isJoinStart(toks, i)) {
			return i
		}
		if depth > 0 && Fold(tok) == "from" {
			i = parseFromClause(toks, i+1, tables, false)
		}
		i++
	}
	return i
}

func isFromTerminator(tok string) bool {
	if tok == ")" || tok == ";" {
		return true
	}
	switch Fold(tok) {
	case "where", "group", "having", "window", "order", "limit", "union", "intersect", "except":
		return true
	}
	return false
}

func isJoinOrClauseKeyword(tok string) bool {
	if isFromTerminator(tok) {
		return true
	}
	switch Fold(tok) {
	case "on", "using", "join", "inner", "left", "right", "full", "outer", "cross", "natural", "indexed", "not":
		return true
	}
	return false
}

func isJoinStart(toks []string, i int) bool {
	_, _, _, ok := parseJoinOp(toks, i)
	return ok
}

func matchingParen(toks []string, open int) int {
	depth := 0
	for i := open; i < len(toks); i++ {
		if toks[i] == "(" {
			depth++
		} else if toks[i] == ")" {
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(toks) - 1
}

func snapshotCounts(tables map[string]TableRef) map[string]int {
	out := make(map[string]int, len(tables))
	for k, v := range tables {
		out[k] = v.Count
	}
	return out
}
