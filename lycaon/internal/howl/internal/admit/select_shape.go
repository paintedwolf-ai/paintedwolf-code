package admit

import "github.com/lycaon/lycaon/internal/howl/hardening"

// TableRef summarizes how a table appears in a statement's FROM/JOIN clauses.
type TableRef struct {
	Count    int
	Nullable bool
	// Supplying counts the references whose rows the query delivers: those in its
	// FROM clause and in the derived tables there, not in other subqueries.
	Supplying      int
	Schemas        map[string]int
	SchemaNullable map[string]bool
}

// CountForSchema returns the reference count and nullability for a resolved
// SQLite schema (e.g. "main", "rec"), combining explicitly qualified references
// to that schema with unqualified references when defaultSchema matches.
func (r TableRef) CountForSchema(schema string, isDefault bool) (count int, nullable bool) {
	key := Fold(schema)
	if n := r.Schemas[key]; n > 0 {
		count += n
		if r.SchemaNullable[key] {
			nullable = true
		}
	}
	if isDefault {
		if n := r.Schemas[""]; n > 0 {
			count += n
			if r.SchemaNullable[""] {
				nullable = true
			}
		}
	}
	return count, nullable
}

// SelectShape classifies whether a statement is a plain SELECT eligible for
// row-level evidence credit, and tracks table occurrences and outer-join
// nullability across the outer query and any derived SELECTs.
type SelectShape struct {
	PlainSelect bool
	Aggregated  bool
	// Limited marks a LIMIT on the query or on a derived table that supplies it.
	Limited bool
	Tables  map[string]TableRef
}

// SuppliesRows reports whether the delivered rows are the rows of this one table,
// read once.
func (s SelectShape) SuppliesRows(table string) bool {
	suppliers := 0
	for _, ref := range s.Tables {
		suppliers += ref.Supplying
	}
	return s.PlainSelect && suppliers == 1 && s.Tables[table].Supplying == 1
}

// ClassifySelect inspects p's SQLite-lexed tokens to decide whether p is a
// plain SELECT without aggregates, DISTINCT, windows (including in ORDER BY),
// compounds, or GROUP BY anywhere in the outer query or derived SELECTs, and
// records every table reference count and outer-join nullability.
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
	if Fold(toks[0]) != "select" {
		// CTEs or other non-SELECT statements never earn row credit, but inspect
		// them for aggregation diagnostics and table references.
		_, agg := inspectNonSelect(toks, &shape, false)
		shape.Aggregated = agg
		return shape
	}
	plain, agg := classifySelectCore(toks, &shape, false, false)
	shape.PlainSelect = plain
	shape.Aggregated = agg
	return shape
}

func inspectNonSelect(toks []string, shape *SelectShape, nested bool) (bool, bool) {
	agg := false
	for i := 0; i < len(toks); i++ {
		if Fold(toks[i]) == "select" {
			end := selectCoreEnd(toks, i)
			_, subAgg := classifySelectCore(toks[i:end], shape, false, nested)
			agg = agg || subAgg
			i = end - 1
		}
	}
	return false, agg
}

func selectCoreEnd(toks []string, start int) int {
	depth := 0
	for i := start; i < len(toks); i++ {
		switch toks[i] {
		case "(":
			depth++
		case ")":
			if depth == 0 {
				return i
			}
			depth--
		case ";":
			if depth == 0 {
				return i
			}
		}
	}
	return len(toks)
}

func classifySelectCore(toks []string, shape *SelectShape, parentNullable, nested bool) (plain bool, aggregated bool) {
	if len(toks) == 0 || Fold(toks[0]) != "select" {
		return false, false
	}
	plain = true
	if len(toks) > 1 && Fold(toks[1]) == "distinct" {
		plain = false
		aggregated = true
	}

	depth := 0
	clause := "select"
	for i := 1; i < len(toks); i++ {
		tok := toks[i]
		f := Fold(tok)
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
		// Window OVER anywhere in this SELECT (select list, ORDER BY, etc.,
		// including parenthesized expressions) disqualifies plain provenance.
		if (clause == "select" || clause == "order") && f == "over" {
			plain = false
			aggregated = true
		}
		if (clause == "select" || clause == "order") && i+1 < len(toks) && toks[i+1] == "(" && (i == 0 || toks[i-1] != ".") {
			if name, ok := callIdentName(tok); ok {
				arity, closeIdx := countCallArguments(toks, i+1)
				hasOver := callHasOverClause(toks, closeIdx)
				switch hardening.ClassifyApprovedFunction(name, arity, hasOver) {
				case hardening.FunctionScalar:
				case hardening.FunctionAggregate, hardening.FunctionWindow:
					plain = false
					aggregated = true
				case hardening.FunctionUnknown:
					plain = false
				}
			}
		}
		if depth != 0 {
			continue
		}
		switch f {
		case "from":
			clause = "from"
			end, subPlain, subAgg := parseFromClause(toks, i+1, shape, parentNullable, nested)
			if !subPlain {
				plain = false
			}
			if subAgg {
				aggregated = true
			}
			i = end
		case "where":
			clause = "where"
		case "order":
			clause = "order"
		case "limit":
			clause = "limit"
			if !nested {
				shape.Limited = true
			}
		case "group", "having", "window", "union", "intersect", "except":
			clause = f
			plain = false
			aggregated = true
		}
	}
	// Also count any tables referenced inside scalar/WHERE/ORDER subqueries so
	// self-references through subqueries are accounted for as nested.
	scanNestedSubqueries(toks, shape)
	return plain, aggregated
}

func scanNestedSubqueries(toks []string, shape *SelectShape) {
	depth := 0
	inFrom := false
	for i := 1; i < len(toks); i++ {
		tok := toks[i]
		f := Fold(tok)
		if depth == 0 {
			switch f {
			case "from":
				inFrom = true
			case "where", "group", "having", "window", "order", "limit", "union", "intersect", "except":
				inFrom = false
			}
		}
		if tok == "(" {
			if !inFrom {
				end := matchingParen(toks, i)
				inner := toks[i+1 : end]
				if len(inner) > 0 && (Fold(inner[0]) == "select" || Fold(inner[0]) == "with") {
					if Fold(inner[0]) == "select" {
						classifySelectCore(inner, shape, false, true)
					} else {
						inspectNonSelect(inner, shape, true)
					}
					i = end
					continue
				}
			}
			depth++
			continue
		}
		if tok == ")" && depth > 0 {
			depth--
		}
	}
}

type tableOccurrence struct {
	name   string
	schema string
}

// parseFromClause scans one FROM clause starting after the FROM keyword and
// returns the index of the last consumed token plus whether all derived SELECTs
// within it kept plain provenance.
func parseFromClause(toks []string, start int, shape *SelectShape, parentNullable, nested bool) (last int, plain bool, aggregated bool) {
	var leftTables []tableOccurrence
	nextNullable := parentNullable
	plain = true
	i := start
	for i < len(toks) {
		if isFromTerminator(toks[i]) {
			return i - 1, plain, aggregated
		}
		factorTables, next, fPlain, fAgg := parseTableFactor(toks, i, shape, nextNullable, nested)
		if !fPlain {
			plain = false
		}
		if fAgg {
			aggregated = true
		}
		leftTables = append(leftTables, factorTables...)
		i = next

		for i < len(toks) {
			if isFromTerminator(toks[i]) {
				return i - 1, plain, aggregated
			}
			f := Fold(toks[i])
			if f == "on" {
				i = skipJoinExpr(toks, i+1, shape)
				continue
			}
			if f == "using" && i+1 < len(toks) && toks[i+1] == "(" {
				i = matchingParen(toks, i+1) + 1
				continue
			}
			break
		}
		if i >= len(toks) || isFromTerminator(toks[i]) {
			return i - 1, plain, aggregated
		}

		leftNullable, rightNullable, nextIdx, ok := parseJoinOp(toks, i)
		if !ok {
			return i - 1, plain, aggregated
		}
		if leftNullable {
			for _, occ := range leftTables {
				markNullable(shape.Tables, occ.name, occ.schema)
			}
		}
		nextNullable = parentNullable || rightNullable
		i = nextIdx
	}
	return len(toks) - 1, plain, aggregated
}

func addTableOccurrence(tables map[string]TableRef, name, schema string, nullable, nested bool) {
	ref := tables[name]
	if ref.Schemas == nil {
		ref.Schemas = map[string]int{}
		ref.SchemaNullable = map[string]bool{}
	}
	ref.Count++
	ref.Schemas[schema]++
	if nullable {
		ref.Nullable = true
		ref.SchemaNullable[schema] = true
	}
	if !nested {
		ref.Supplying++
	}
	tables[name] = ref
}

func markNullable(tables map[string]TableRef, name, schema string) {
	ref := tables[name]
	if ref.SchemaNullable == nil {
		ref.SchemaNullable = map[string]bool{}
	}
	ref.Nullable = true
	ref.SchemaNullable[schema] = true
	tables[name] = ref
}

func parseTableFactor(toks []string, i int, shape *SelectShape, nullable, nested bool) ([]tableOccurrence, int, bool, bool) {
	if i >= len(toks) {
		return nil, i, true, false
	}
	if toks[i] == "(" {
		end := matchingParen(toks, i)
		inner := toks[i+1 : end]
		before := snapshotSchemaCounts(shape.Tables)
		var plain, agg bool
		if len(inner) > 0 && Fold(inner[0]) == "select" {
			plain, agg = classifySelectCore(inner, shape, nullable, nested)
		} else if len(inner) > 0 && (Fold(inner[0]) == "with" || Fold(inner[0]) == "values") {
			plain, agg = inspectNonSelect(inner, shape, nested)
		} else {
			_, plain, agg = parseFromClause(inner, 0, shape, nullable, nested)
		}
		var found []tableOccurrence
		for name, ref := range shape.Tables {
			for schema, n := range ref.Schemas {
				if n > before[tableOccurrence{name: name, schema: schema}] {
					if nullable {
						markNullable(shape.Tables, name, schema)
					}
					found = append(found, tableOccurrence{name: name, schema: schema})
				}
			}
		}
		i = skipAliasAndIndexHint(toks, end+1)
		return found, i, plain, agg
	}

	// [schema .] table_name [(args)] [[AS] alias] [INDEXED BY idx | NOT INDEXED]
	schemaName := ""
	nameTok := toks[i]
	i++
	if i+1 < len(toks) && toks[i] == "." {
		schemaName = Identifier(nameTok)
		nameTok = toks[i+1]
		i += 2
	}
	name := Identifier(nameTok)
	if name != "" {
		addTableOccurrence(shape.Tables, name, schemaName, nullable, nested)
	}
	if i < len(toks) && toks[i] == "(" {
		end := matchingParen(toks, i)
		scanNestedSubqueries(toks[i:end+1], shape)
		i = end + 1
	}
	i = skipAliasAndIndexHint(toks, i)
	if name == "" {
		return nil, i, true, false
	}
	return []tableOccurrence{{name: name, schema: schemaName}}, i, true, false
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

func skipJoinExpr(toks []string, i int, shape *SelectShape) int {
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
		if depth > 0 && Fold(tok) == "select" {
			end := selectCoreEnd(toks, i)
			classifySelectCore(toks[i:end], shape, false, true)
			i = end
			continue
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
		switch toks[i] {
		case "(":
			depth++
		case ")":
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return len(toks)
}

func snapshotSchemaCounts(tables map[string]TableRef) map[tableOccurrence]int {
	snap := make(map[tableOccurrence]int, len(tables))
	for name, ref := range tables {
		for schema, n := range ref.Schemas {
			snap[tableOccurrence{name: name, schema: schema}] = n
		}
	}
	return snap
}

func callIdentName(tok string) (string, bool) {
	if tok == "" {
		return "", false
	}
	if tok[0] == '"' || tok[0] == '`' || tok[0] == '[' {
		name := Identifier(tok)
		return name, name != ""
	}
	c := tok[0]
	if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_') {
		return "", false
	}
	f := Fold(tok)
	if isSQLCallKeyword(f) {
		return "", false
	}
	return f, true
}

func isSQLCallKeyword(f string) bool {
	switch f {
	case "select", "distinct", "all", "from", "where", "group", "having", "window", "order", "limit",
		"union", "intersect", "except", "values", "with", "as", "on", "using", "join", "case", "when",
		"then", "else", "end", "cast", "exists", "in", "not", "and", "or", "is", "between", "like",
		"glob", "match", "regexp", "over", "filter", "partition", "by", "collate", "escape":
		return true
	}
	return false
}

// countCallArguments counts top-level comma-separated arguments inside the
// parenthesized call starting at open, returning (arity, closeIdx).
func countCallArguments(toks []string, open int) (int, int) {
	closeIdx := matchingParen(toks, open)
	if closeIdx <= open+1 || closeIdx >= len(toks) {
		return 0, closeIdx
	}
	arity := 1
	depth := 0
	for i := open + 1; i < closeIdx; i++ {
		switch toks[i] {
		case "(":
			depth++
		case ")":
			if depth > 0 {
				depth--
			}
		case ",":
			if depth == 0 {
				arity++
			}
		}
	}
	return arity, closeIdx
}

// callHasOverClause reports whether a function call ending at closeIdx is
// followed by an optional FILTER (...) clause and an OVER window clause.
func callHasOverClause(toks []string, closeIdx int) bool {
	i := closeIdx + 1
	if i < len(toks) && Fold(toks[i]) == "filter" && i+1 < len(toks) && toks[i+1] == "(" {
		i = matchingParen(toks, i+1) + 1
	}
	return i < len(toks) && Fold(toks[i]) == "over"
}
