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
	checkFullSQLRows(tokens, specs, rc)
	if req.Mode == ModeChange {
		top := topLevelTokens(tokens)
		limited := slices.ContainsFunc(top, func(tok Token) bool { return tok.Upper == "LIMIT" })
		if limited && !fullSQLOrderIsTotal(top) {
			rc.add(Refusal{Reason: RefusalUnstableOrder})
		}
	}
}

// checkFullSQLRows applies the rules of checkRowChoice and of function calls to every
// SELECT of a statement. One that cannot be read here is refused when its answer may
// depend on which row SQLite reads first.
func checkFullSQLRows(tokens []Token, specs map[string]RelationSpec, rc *refusalCollector) {
	ast, err := ParseFull(tokens)
	if err == nil {
		checkQueryRows(ast, false, specs, rc)
		return
	}
	for i, tok := range tokens {
		called := i+1 < len(tokens) && tokens[i+1].Raw == "("
		spec, known := LookupFunction(tok.Value)
		switch {
		case tok.Kind == TokIdent && tok.Upper == "ROWS", known && called && spec.OrderSensitive:
			rc.add(Refusal{Reason: RefusalOrderSensitive, Function: spec.Name})
		case tok.Kind == TokIdent && (tok.Upper == "GROUP" || tok.Upper == "HAVING"), known && called && spec.Aggregate:
			rc.add(Refusal{Reason: RefusalUnprovable, Function: spec.Name})
		case tok.Upper == "SELECT" && i > 1 && tokens[i-1].Raw == "(" && !slices.Contains([]string{"FROM", "JOIN", "IN", "EXISTS", "AS", "MATERIALIZED"}, tokens[i-2].Upper):
			rc.add(Refusal{Reason: RefusalUnprovable})
		}
	}
}

// checkQueryRows checks a query and those inside it, and describes its result as a
// table for the query around it. A query used as one value must have one row to take
// it from.
func checkQueryRows(query *QueryAST, value bool, around map[string]RelationSpec, rc *refusalCollector) RelationSpec {
	specs := maps.Clone(around)
	for _, named := range query.With {
		key := qualifiedReadKey("", named.Name)
		// A recursive query reads its own rows, which have no known key.
		specs[key] = RelationSpec{}
		result := checkQueryRows(named.Query, false, specs, rc)
		if len(named.Columns) > 0 {
			result = RelationSpec{OneRow: result.OneRow}
			for _, column := range named.Columns {
				result.Columns = append(result.Columns, strings.ToLower(column))
			}
		}
		specs[key] = result
	}
	inner := func(exprs []Expr) {
		for _, e := range exprs {
			walk(e, func(node Expr) bool {
				switch n := node.(type) {
				case FuncCallExpr:
					checkFuncCallExpr(n, rc)
				case SubqueryExpr:
					checkQueryRows(n.Query, !n.Set, specs, rc)
					return false
				}
				return true
			})
		}
	}
	for _, br := range query.Branches {
		for _, tr := range branchTables(br) {
			if tr.Query != nil {
				specs[qualifiedReadKey(tr.Schema, tr.Name)] = checkQueryRows(tr.Query, false, specs, rc)
			}
		}
		checkRowChoice(br, branchAliases(br), specs, rc)
		inner(slices.Concat(branchExprs(br), br.GroupExprs))
	}
	if len(query.Branches) > 1 {
		inner(query.exprs())
	}
	result := queryResult(query, specs)
	if value && !result.OneRow && !firstRowIsCertain(query, specs) {
		refusal := Refusal{Reason: RefusalOrderSensitive}
		if c, ok := query.Branches[0].Columns[0].Expr.(ColumnRef); ok {
			refusal.Column = c.Column
		}
		rc.add(refusal)
	}
	return result
}

// firstRowIsCertain reports whether the first row of a query has the same values
// however SQLite reads the tables.
func firstRowIsCertain(query *QueryAST, specs map[string]RelationSpec) bool {
	if len(query.Branches) > 1 {
		return false
	}
	br := query.Branches[0]
	scope, fixed := fixedColumns(br, specs)
	columns, items := resultOrder(br)
	ordered := map[ColumnRef]bool{}
	scope.know(ordered, columns)
	total := scope.identified(ordered)
	if br.grouped() {
		total = len(br.GroupExprs) == 0 && !slices.ContainsFunc(br.GroupBy, func(c ColumnRef) bool { return !ordered[scope.resolve(c)] })
	}
	if total {
		return true
	}
	for i, item := range br.Columns {
		c, column := item.Expr.(ColumnRef)
		if item.Star || !items[i] && !isFixed(item.Expr, scope, fixed) && !(column && ordered[scope.resolve(c)]) {
			return false
		}
	}
	return true
}

// resultOrder returns the table columns and the result columns that ORDER BY names.
// A name without a table means a result column before one of a table.
func resultOrder(br *SelectBranch) ([]ColumnRef, map[int]bool) {
	var columns []ColumnRef
	items := map[int]bool{}
	for _, by := range br.OrderBy {
		at := -1
		switch e := by.Expr.(type) {
		case ColumnRef:
			at = slices.IndexFunc(br.Columns, func(item SelectItem) bool {
				return e.Table == "" && item.Alias != "" && strings.EqualFold(item.Alias, e.Column)
			})
			if at < 0 {
				columns = append(columns, e)
			}
		case LiteralExpr:
			if e.Value.Type == ParamInteger {
				at = int(e.Value.Int64) - 1
			}
		}
		if at >= 0 && at < len(br.Columns) {
			items[at] = true
			if c, ok := br.Columns[at].Expr.(ColumnRef); ok {
				columns = append(columns, c)
			}
		}
	}
	return columns, items
}

// hasOneRow reports whether a query returns one certain row at most.
func hasOneRow(query *QueryAST, specs map[string]RelationSpec) bool {
	if n, ok := query.Limit.(LiteralExpr); ok && n.Value.Type == ParamInteger {
		// Which row a LIMIT 1 lets through must not depend on the reading order.
		if n.Value.Int64 == 0 || n.Value.Int64 == 1 && firstRowIsCertain(query, specs) {
			return true
		}
	}
	if len(query.Branches) > 1 {
		return false
	}
	br := query.Branches[0]
	if br.From == nil {
		return !br.values
	}
	scope, fixed := fixedColumns(br, specs)
	if br.grouped() {
		return len(br.GroupExprs) == 0 && !slices.ContainsFunc(br.GroupBy, func(c ColumnRef) bool { return !fixed[scope.resolve(c)] })
	}
	return scope.identified(fixed)
}

// fixedColumns returns the columns that the conditions of a SELECT hold to one value
// from outside of its tables.
func fixedColumns(br *SelectBranch, specs map[string]RelationSpec) (rowScope, map[ColumnRef]bool) {
	scope := branchScope(br, specs)
	scope.joins = append(slices.Clone(scope.joins), JoinClause{Kind: "INNER", On: br.Where})
	var fixed []ColumnRef
	for _, join := range scope.joins {
		if join.Kind != "INNER" {
			continue
		}
		for _, term := range topLevelConjuncts(join.On) {
			eq, ok := term.(BinaryExpr)
			if !ok || eq.Op != "=" {
				continue
			}
			for _, side := range [][2]Expr{{eq.Left, eq.Right}, {eq.Right, eq.Left}} {
				if c, ok := side[0].(ColumnRef); ok && scope.has(c) && isFixed(side[1], scope, nil) {
					fixed = append(fixed, c)
				}
			}
		}
	}
	known := map[ColumnRef]bool{}
	scope.know(known, fixed)
	return scope, known
}

// isFixed reports whether an expression has one value for all rows of the scope.
func isFixed(e Expr, scope rowScope, fixed map[ColumnRef]bool) bool {
	same := true
	walk(e, func(node Expr) bool {
		switch n := node.(type) {
		case SubqueryExpr, ExistsExpr:
			same = false
		case FuncCallExpr:
			same = same && n.Over == nil && !n.aggregates()
		case ColumnRef:
			own := scope.has(n) || n.Table == "" && !scope.complete()
			same = same && (!own || fixed[scope.resolve(n)])
		}
		return same
	})
	return same
}

// queryResult describes the columns that a query shows. It knows a key when each
// row is one row of a single table, or one group.
func queryResult(query *QueryAST, specs map[string]RelationSpec) RelationSpec {
	br := query.Branches[0]
	scope, aliases := branchScope(br, specs), branchAliases(br)
	out := RelationSpec{OneRow: hasOneRow(query, specs)}
	shown := map[ColumnRef]string{}
	var integers []string
	show := func(c ColumnRef, name string) {
		out.Columns = append(out.Columns, strings.ToLower(name))
		shown[scope.resolve(c)] = strings.ToLower(name)
		if isProvenIntegerExpr(c, aliases, specs) {
			integers = append(integers, strings.ToLower(name))
		}
	}
	for _, item := range br.Columns {
		c, column := item.Expr.(ColumnRef)
		switch {
		case item.Star:
			for _, tr := range scope.tables {
				if item.TableStar != "" && !strings.EqualFold(item.TableStar, tr.EffectiveName()) {
					continue
				}
				if len(scope.spec(tr).Columns) == 0 {
					return RelationSpec{OneRow: out.OneRow}
				}
				for _, name := range scope.spec(tr).Columns {
					show(ColumnRef{Table: tr.EffectiveName(), Column: name}, name)
				}
			}
		case item.Alias != "" && !column:
			out.Columns = append(out.Columns, strings.ToLower(item.Alias))
			if isProvenIntegerExpr(item.Expr, aliases, specs) {
				integers = append(integers, strings.ToLower(item.Alias))
			}
		case item.Alias != "":
			show(c, item.Alias)
		case column:
			show(c, c.Column)
		}
	}
	if len(query.Branches) > 1 {
		return out
	}
	named := map[string]int{}
	for _, name := range out.Columns {
		named[name]++
	}
	out.IntegerColumns = slices.DeleteFunc(integers, func(name string) bool { return named[name] > 1 })
	keep := func(columns []ColumnRef) {
		key := KeySpec{Stability: KeyStable, Disclosure: KeyDisclosureHashed}
		for _, c := range columns {
			name := shown[scope.resolve(c)]
			// Of two columns with one name, only one can be read by it.
			if name == "" || named[name] > 1 {
				return
			}
			key.Columns = append(key.Columns, name)
		}
		if len(key.Columns) > 0 {
			out.Keys = append(out.Keys, key)
		}
	}
	switch {
	case len(br.GroupExprs) > 0:
	case len(br.GroupBy) > 0:
		keep(br.GroupBy)
	case len(scope.tables) == 1:
		for _, key := range scope.spec(scope.tables[0]).Keys {
			columns := make([]ColumnRef, len(key.Columns))
			for i, column := range key.Columns {
				columns[i] = ColumnRef{Table: scope.tables[0].EffectiveName(), Column: column}
			}
			keep(columns)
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
