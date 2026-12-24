package sqlshape

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

func checkFullSQL(req AnalyzeRequest, tokens []Token, specs map[string]RelationSpec, readCols map[string]map[string]bool, out *Analysis, rc *refusalCollector) {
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
		if spec.RequiresTarget {
			rc.add(Refusal{Reason: RefusalTargetUnbound, Relation: rel})
		}
	}
	checkFullSQLOrder(tokens, specs, rc)
	if req.Mode == ModeChange {
		top := topLevelTokens(tokens)
		out.HasLimit = slices.ContainsFunc(top, func(tok Token) bool { return tok.Upper == "LIMIT" })
		if out.HasLimit && !fullSQLOrderIsTotal(top) {
			rc.add(Refusal{Reason: RefusalUnstableOrder})
		}
	}
}

// checkFullSQLOrder refuses a call whose result depends on the order of rows that
// its ORDER BY leaves equal.
func checkFullSQLOrder(tokens []Token, specs map[string]RelationSpec, rc *refusalCollector) {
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
		if sensitive && !orderNamesKeys(order, specs) {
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

// orderNamesKeys reports whether an ORDER BY names a unique key of every relation
// the statement reads, so that no two rows are equal in it.
func orderNamesKeys(tokens []Token, specs map[string]RelationSpec) bool {
	top := topLevelTokens(tokens)
	order := slices.IndexFunc(top, func(tok Token) bool { return tok.Kind == TokIdent && tok.Upper == "ORDER" })
	if order < 0 {
		return false
	}
	named := map[string]bool{}
	for _, term := range splitCommas(top[order+2:]) {
		for i, tok := range term {
			if i+1 < len(term) && term[i+1].Raw == "." || tok.Raw == "." {
				continue
			}
			if tok.Kind == TokIdent || tok.Kind == TokQuotedIdent {
				named[strings.ToLower(tok.Value)] = true
			}
			break
		}
	}
	return namesKeyOfEach(slices.Collect(maps.Keys(specs)), named, specs)
}

func namesKeyOfEach(relations []string, columns map[string]bool, specs map[string]RelationSpec) bool {
	for _, rel := range relations {
		if !slices.ContainsFunc(specs[rel].Keys, func(k KeySpec) bool { return allColsInSet(k.Columns, columns) }) {
			return false
		}
	}
	return len(relations) > 0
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
		for len(term) > 1 && slices.Contains([]string{"ASC", "DESC", "NULLS", "FIRST", "LAST"}, term[len(term)-1].Upper) {
			term = term[:len(term)-1]
		}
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
