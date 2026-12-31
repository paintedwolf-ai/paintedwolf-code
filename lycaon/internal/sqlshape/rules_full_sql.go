package sqlshape

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

func checkFullSQL(req AnalyzeRequest, tokens []Token, specs map[string]RelationSpec, readCols map[string]map[string]bool, rc *refusalCollector) {
	for rel, cols := range readCols {
		spec, ok := specs[rel]
		if !ok {
			continue
		}
		for col := range cols {
			if slices.Contains(spec.SnapshotScoped, col) {
				rc.add(Refusal{Reason: RefusalSnapshotScopedID, Relation: rel, Column: col})
			}
		}
		if spec.QuestionRelation {
			rc.add(Refusal{Reason: RefusalKindRequired, Relation: rel})
		}
	}
	checkFullSQLOrder(tokens, specs, rc)
	if req.Mode == ModeChange {
		top := topLevelTokens(tokens)
		limited := slices.ContainsFunc(top, func(tok Token) bool { return tok.Upper == "LIMIT" })
		if limited && !fullSQLOrderIsTotal(top) {
			rc.add(Refusal{Reason: RefusalUnstableOrder})
		}
	}
}

// checkFullSQLOrder refuses a call whose result depends on the order of rows that
// its ORDER BY leaves equal.
func checkFullSQLOrder(tokens []Token, specs map[string]RelationSpec, rc *refusalCollector) {
	named := namedQueries(tokens, specs)
	for i, tok := range tokens {
		spec, ok := LookupFunction(tok.Value)
		if !ok || tok.Kind != TokIdent && tok.Kind != TokQuotedIdent || i+1 == len(tokens) || tokens[i+1].Raw != "(" {
			continue
		}
		args, next := parenthesized(tokens, i+1)
		order, sensitive := args, spec.OrderSensitive
		integer := len(args) == 1 && args[0].Kind == TokInt || len(args) > 1 && args[0].Upper == "COUNT" && callEnds(args, 1)
		if spec.OrderInsensitiveIfInt && integer {
			sensitive = false
		}
		if next < len(tokens) && tokens[next].Upper == "FILTER" {
			_, next = parenthesized(tokens, next+1)
		}
		if next+1 < len(tokens) && tokens[next].Upper == "OVER" {
			frame := tokens
			if tokens[next+1].Raw == "(" {
				frame, _ = parenthesized(tokens, next+1)
				order = frame
			}
			// A frame counted in rows cuts between equal ones.
			sensitive = sensitive || slices.ContainsFunc(frame, func(t Token) bool { return t.Kind == TokIdent && t.Upper == "ROWS" })
		}
		if sensitive && !orderNamesKeys(order, enclosingSelect(tokens, i), named) {
			rc.add(Refusal{Reason: RefusalOrderSensitive, Function: spec.Name})
		}
	}
}

// parenthesized returns what stands between the parenthesis at open and the one
// that closes it, and the index after that.
func parenthesized(tokens []Token, open int) ([]Token, int) {
	depth := 0
	for i := open; i < len(tokens); i++ {
		switch tokens[i].Raw {
		case "(":
			depth++
		case ")":
			depth--
		}
		if depth == 0 {
			return tokens[min(open+1, i):i], i + 1
		}
	}
	return nil, len(tokens)
}

func callEnds(tokens []Token, open int) bool {
	_, next := parenthesized(tokens, open)
	return next == len(tokens)
}

// orderNamesKeys reports whether an ORDER BY names a unique key of every table that
// the SELECT around it joins, so that no two rows are equal in it.
func orderNamesKeys(tokens, around []Token, specs map[string]RelationSpec) bool {
	top := topLevelTokens(tokens)
	order := slices.IndexFunc(top, func(tok Token) bool { return tok.Kind == TokIdent && tok.Upper == "ORDER" })
	from := slices.IndexFunc(topLevelTokens(around), func(tok Token) bool { return tok.Kind == TokIdent && tok.Upper == "FROM" })
	if order < 0 || from < 0 {
		return false
	}
	terms := top[order+2:]
	if frame := slices.IndexFunc(terms, func(tok Token) bool {
		return tok.Kind == TokIdent && slices.Contains([]string{"ROWS", "RANGE", "GROUPS"}, tok.Upper)
	}); frame >= 0 {
		terms = terms[:frame]
	}
	var columns []ColumnRef
	for _, term := range splitCommas(terms) {
		if c, ok := orderedColumn(term); ok {
			columns = append(columns, c)
		}
	}
	var br SelectBranch
	sources := parser{tokens: around, pos: slices.Index(around, topLevelTokens(around)[from]) + 1, anyJoin: true}
	if err := sources.parseSources(&br); err != nil {
		return false
	}
	// Any other way to join tables is not read here.
	if next := sources.peek(); next.Kind != TokEOF && next.Raw != ";" && !slices.Contains([]string{"WHERE", "GROUP", "HAVING", "WINDOW", "ORDER", "LIMIT"}, next.Upper) {
		return false
	}
	return branchScope(&br, specs).ordersEveryRow(columns)
}

// withoutDirection leaves out how a term of an ORDER BY sorts.
func withoutDirection(term []Token) []Token {
	for len(term) > 1 && slices.Contains([]string{"ASC", "DESC", "NULLS", "FIRST", "LAST"}, term[len(term)-1].Upper) {
		term = term[:len(term)-1]
	}
	return term
}

// orderedColumn returns the column that a term of an ORDER BY names. A collation or
// an expression can make different values equal.
func orderedColumn(term []Token) (ColumnRef, bool) {
	term = withoutDirection(term)
	p := parser{tokens: term}
	e, err := p.parsePrimary()
	c, ok := e.(ColumnRef)
	return c, err == nil && ok && p.pos == len(term)
}

// enclosingSelect returns the innermost SELECT around the token at i.
func enclosingSelect(tokens []Token, i int) []Token {
	depth, outermost, end := 0, 0, len(tokens)
	for j := i; j >= 0; j-- {
		switch tokens[j].Raw {
		case ")":
			depth++
		case "(":
			depth--
			outermost = min(outermost, depth)
		}
		if tokens[j].Kind != TokIdent || tokens[j].Upper != "SELECT" || depth > outermost {
			continue
		}
		depth = 0
		for k := j; k < len(tokens); k++ {
			switch tokens[k].Raw {
			case "(":
				depth++
			case ")":
				depth--
			}
			if depth < 0 || depth == 0 && tokens[k].Kind == TokIdent && slices.Contains([]string{"UNION", "INTERSECT", "EXCEPT"}, tokens[k].Upper) {
				end = k
				break
			}
		}
		return tokens[j:end]
	}
	return nil
}

// namedQueries adds the queries of WITH to the relations. One that only picks rows
// of a table keeps the keys that it shows.
func namedQueries(tokens []Token, specs map[string]RelationSpec) map[string]RelationSpec {
	all := maps.Clone(specs)
	defined := map[string]bool{}
	for i, tok := range tokens {
		if i == 0 || tok.Kind != TokIdent || tok.Upper != "AS" {
			continue
		}
		open := i + 1
		for open < len(tokens) && (tokens[open].Upper == "NOT" || tokens[open].Upper == "MATERIALIZED") {
			open++
		}
		if open+1 >= len(tokens) || tokens[open].Raw != "(" || !slices.Contains([]string{"SELECT", "WITH", "VALUES"}, tokens[open+1].Upper) {
			continue
		}
		body, _ := parenthesized(tokens, open)
		name, renamed := i-1, tokens[i-1].Raw == ")"
		for renamed && name > 0 && tokens[name].Raw != "(" {
			name--
		}
		if renamed {
			name--
		}
		key := qualifiedReadKey("", tokens[max(name, 0)].Value)
		spec := RelationSpec{}
		if !renamed && !defined[key] {
			spec = pickedRows(body, all)
		}
		all[key], defined[key] = spec, true
	}
	return all
}

// pickedRows describes the result of a query. It has keys only when each row is
// one row of a single table.
func pickedRows(query []Token, specs map[string]RelationSpec) RelationSpec {
	ast, err := ParseStrict(query)
	if err != nil || len(ast.Branches) > 1 {
		return RelationSpec{}
	}
	br := ast.Branches[0]
	if br.From == nil || len(br.Joins) > 0 {
		return RelationSpec{}
	}
	source := branchScope(br, specs).spec(*br.From)
	var out RelationSpec
	for _, column := range source.Columns {
		if projectsColumn(br, column) {
			out.Columns = append(out.Columns, column)
		}
	}
	for _, key := range source.Keys {
		if !slices.ContainsFunc(key.Columns, func(column string) bool { return !projectsColumn(br, column) }) {
			out.Keys = append(out.Keys, key)
		}
	}
	return out
}

// topLevelTokens leaves out what stands in parentheses, and keeps them.
func topLevelTokens(tokens []Token) []Token {
	var top []Token
	depth := 0
	for _, tok := range tokens {
		if tok.Raw == ")" {
			depth--
		}
		if depth == 0 {
			top = append(top, tok)
		}
		if tok.Raw == "(" {
			depth++
		}
	}
	return top
}

// fullSQLOrderIsTotal reports whether the outer ORDER BY names every column of
// the result, so that LIMIT always cuts at the same row. A result column counts
// by its name or its position.
func fullSQLOrderIsTotal(top []Token) bool {
	word := func(from int, words ...string) int {
		i := slices.IndexFunc(top[from:], func(tok Token) bool { return tok.Kind == TokIdent && slices.Contains(words, tok.Upper) })
		if i < 0 {
			return len(top)
		}
		return from + i
	}
	list, order := word(0, "SELECT")+1, word(0, "ORDER")+2
	if list > len(top) || order > len(top) {
		return false
	}
	ordered := map[string]bool{}
	for _, term := range splitCommas(top[order:word(order, "LIMIT")]) {
		term = withoutDirection(term)
		// A collation or an expression can make different values equal.
		if !slices.ContainsFunc(term, func(tok Token) bool {
			return tok.Kind != TokIdent && tok.Kind != TokQuotedIdent && tok.Kind != TokInt && tok.Raw != "."
		}) {
			ordered[spelled(term)] = true
		}
	}
	if list < len(top) && (top[list].Upper == "DISTINCT" || top[list].Upper == "ALL") {
		list++
	}
	for i, item := range splitCommas(top[list:word(list, "FROM", "UNION", "INTERSECT", "EXCEPT", "ORDER")]) {
		if len(item) == 0 || item[len(item)-1].Raw == "*" {
			return false
		}
		named := len(item) == 1 || item[len(item)-2].Raw == "." || item[len(item)-2].Upper == "AS"
		if !ordered[strconv.Itoa(i+1)] && !ordered[spelled(item)] && (!named || !ordered[spelled(item[len(item)-1:])]) {
			return false
		}
	}
	return true
}

// spelled writes names and positions the same way whatever their case, their
// quotes and the space between them.
func spelled(tokens []Token) string {
	words := make([]string, len(tokens))
	for i, tok := range tokens {
		words[i] = strings.ToLower(tok.Value)
	}
	return strings.Join(words, " ")
}

func splitCommas(tokens []Token) [][]Token {
	parts := [][]Token{nil}
	for _, tok := range tokens {
		if tok.Raw == "," {
			parts = append(parts, nil)
			continue
		}
		parts[len(parts)-1] = append(parts[len(parts)-1], tok)
	}
	return parts
}
