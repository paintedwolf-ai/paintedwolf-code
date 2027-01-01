package sqlshape

import (
	"reflect"
	"slices"
	"strings"
)

// rowScope holds the tables whose rows one SELECT joins. A column belongs to one
// use of a table, so two uses of the same table have different columns.
type rowScope struct {
	tables []TableRef
	joins  []JoinClause
	specs  map[string]RelationSpec
}

func branchScope(br *SelectBranch, specs map[string]RelationSpec) rowScope {
	return rowScope{tables: branchTables(br), joins: br.Joins, specs: specs}
}

func (s rowScope) spec(tr TableRef) RelationSpec {
	return s.specs[qualifiedReadKey(tr.Schema, tr.Name)]
}

// has reports whether a column is known to come from one of the tables.
func (s rowScope) has(c ColumnRef) bool {
	return slices.ContainsFunc(s.tables, func(tr TableRef) bool {
		if c.Table != "" {
			return strings.EqualFold(c.Table, tr.EffectiveName())
		}
		return slices.Contains(s.spec(tr).Columns, strings.ToLower(c.Column))
	})
}

// complete reports whether the columns of every table are known.
func (s rowScope) complete() bool {
	return !slices.ContainsFunc(s.tables, func(tr TableRef) bool { return len(s.spec(tr).Columns) == 0 })
}

// resolve names a column by the table it comes from. The table stays empty when
// that is not known, or when joined tables share the column.
func (s rowScope) resolve(c ColumnRef) ColumnRef {
	c.Table, c.Column = strings.ToLower(c.Table), strings.ToLower(c.Column)
	if c.Table != "" {
		return c
	}
	for _, tr := range s.tables {
		if len(s.tables) == 1 || slices.Contains(s.spec(tr).Columns, c.Column) {
			if c.Table != "" {
				return ColumnRef{Column: c.Column}
			}
			c.Table = tr.EffectiveName()
		}
	}
	return c
}

// follow adds the columns that the joins make equal to known ones. Outer joins may
// produce many unmatched rows with the same nulls on the right, so only the
// preserved side can identify the joined side.
func (s rowScope) follow(known map[ColumnRef]bool) {
	for changed := true; changed; {
		changed = false
		for _, join := range s.joins {
			if join.Kind != "INNER" && join.Kind != "LEFT" {
				continue
			}
			for _, term := range topLevelConjuncts(join.On) {
				eq, ok := term.(BinaryExpr)
				if !ok || eq.Op != "=" {
					continue
				}
				a, left := eq.Left.(ColumnRef)
				b, right := eq.Right.(ColumnRef)
				if !left || !right {
					continue
				}
				a, b = s.resolve(a), s.resolve(b)
				if a.Table == "" || b.Table == "" || known[a] == known[b] {
					continue
				}
				if known[b] {
					a, b = b, a
				}
				if join.Kind == "LEFT" && (b.Table != join.Table.EffectiveName() || a.Table == b.Table) {
					continue
				}
				known[b], changed = true, true
			}
		}
	}
}

// key returns a unique key of the table whose columns are all known. One row needs
// no columns to be told apart.
func (s rowScope) key(tr TableRef, known map[ColumnRef]bool) (KeySpec, bool) {
	if s.spec(tr).OneRow {
		return KeySpec{}, true
	}
	for _, k := range s.spec(tr).Keys {
		if len(k.Columns) > 0 && !slices.ContainsFunc(k.Columns, func(col string) bool {
			return !known[ColumnRef{Table: tr.EffectiveName(), Column: strings.ToLower(col)}]
		}) {
			return k, true
		}
	}
	return KeySpec{}, false
}

// ordersEveryRow reports whether no two joined rows are equal in all of these
// columns.
func (s rowScope) ordersEveryRow(columns []ColumnRef) bool {
	known := map[ColumnRef]bool{}
	s.know(known, columns)
	return s.identified(known)
}

func (s rowScope) know(known map[ColumnRef]bool, columns []ColumnRef) {
	for _, c := range columns {
		if c = s.resolve(c); c.Table != "" {
			known[c] = true
		}
	}
	s.follow(known)
}

// identified reports whether the known columns belong to one joined row at most.
func (s rowScope) identified(known map[ColumnRef]bool) bool {
	return len(s.tables) > 0 && !slices.ContainsFunc(s.tables, func(tr TableRef) bool {
		_, ok := s.key(tr, known)
		return !ok
	})
}

func orderColumns(items []OrderItem) []ColumnRef {
	var columns []ColumnRef
	for _, item := range items {
		if c, ok := item.Expr.(ColumnRef); ok {
			columns = append(columns, c)
		}
	}
	return columns
}

// checkRowChoice refuses results that depend on which row SQLite reads first: a
// call over rows that its order leaves equal, and a column that differs within a
// group.
func checkRowChoice(br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, rc *refusalCollector) {
	scope := branchScope(br, specs)
	for _, e := range branchExprs(br) {
		walk(e, func(node Expr) bool {
			switch n := node.(type) {
			case ExistsExpr, SubqueryExpr:
				return false
			case FuncCallExpr:
				order, rows := n.OrderBy, false
				if n.Over != nil {
					order, rows = br.window(n.Over)
				}
				spec, _ := LookupFunction(n.Name)
				integer := spec.OrderInsensitiveIfInt && len(n.Args) == 1 && isProvenIntegerExpr(n.Args[0], aliases, specs)
				// A frame counted in rows cuts between equal ones. Ranks ignore the frame.
				if (rows && spec.Aggregate || spec.OrderSensitive && !integer) && !scope.ordersEveryRow(orderColumns(order)) {
					rc.add(Refusal{Reason: RefusalOrderSensitive, Function: n.Name})
				}
			}
			return true
		})
	}
	if br.grouped() {
		checkGroupedColumns(br, scope, rc)
	}
}

// grouped reports whether each row of the result combines rows.
func (br *SelectBranch) grouped() bool {
	grouped := len(br.GroupBy) > 0 || len(br.GroupExprs) > 0 || br.Having != nil
	for _, e := range branchExprs(br) {
		walk(e, func(node Expr) bool {
			switch n := node.(type) {
			case ExistsExpr, SubqueryExpr:
				return false
			case FuncCallExpr:
				grouped = grouped || n.aggregates()
			}
			return true
		})
	}
	return grouped
}

// window returns the order of a window and whether its frame is counted in rows,
// with what it takes from a named one.
func (br *SelectBranch) window(w *Window) (order []OrderItem, rows bool) {
	for range len(br.Windows) + 1 {
		if len(order) == 0 {
			order = w.OrderBy
		}
		rows = rows || w.Rows
		if w = br.Windows[strings.ToLower(w.Base)]; w == nil {
			break
		}
	}
	return order, rows
}

// rowOfExtreme returns the column whose greatest or least value picks the row that
// SQLite reads the other columns from.
func rowOfExtreme(br *SelectBranch) (c ColumnRef, found bool) {
	calls := 0
	for _, e := range branchExprs(br) {
		walk(e, func(node Expr) bool {
			switch node.(type) {
			case ExistsExpr, SubqueryExpr:
				return false
			}
			fn, ok := node.(FuncCallExpr)
			if ok && fn.aggregates() && (fn.Name == "max" || fn.Name == "min") {
				calls++
				c, found = ColumnRef{}, false
				if len(fn.Args) == 1 && fn.Filter == nil {
					c, found = fn.Args[0].(ColumnRef)
				}
			}
			return true
		})
	}
	return c, found && calls == 1
}

// checkGroupedColumns refuses a column outside an aggregate that the groups do not
// determine. A group that names a table's key determines all of its columns.
func checkGroupedColumns(br *SelectBranch, scope rowScope, rc *refusalCollector) {
	alias := func(c ColumnRef) int {
		if c.Table != "" {
			return -1
		}
		return slices.IndexFunc(br.Columns, func(item SelectItem) bool { return item.Alias != "" && strings.EqualFold(item.Alias, c.Column) })
	}
	known, groupedItems := map[ColumnRef]bool{}, map[int]bool{}
	for _, g := range br.GroupBy {
		// SQLite reads a name here as a column before it reads it as an alias.
		if i := alias(g); i >= 0 && !scope.has(g) && scope.complete() {
			groupedItems[i] = true
			c, ok := br.Columns[i].Expr.(ColumnRef)
			if !ok {
				continue
			}
			g = c
		}
		known[scope.resolve(g)] = true
	}
	if c, ok := rowOfExtreme(br); ok {
		known[scope.resolve(c)] = true
	}
	scope.follow(known)
	keyed := func(table string) bool {
		return !slices.ContainsFunc(scope.tables, func(tr TableRef) bool {
			_, ok := scope.key(tr, known)
			return !ok && (table == "" || strings.EqualFold(table, tr.EffectiveName()))
		})
	}
	var check func(e Expr, nested rowScope)
	var checkInner func(query *QueryAST, nested rowScope)
	checkInner = func(query *QueryAST, nested rowScope) {
		for _, named := range query.With {
			checkInner(named.Query, nested)
		}
		for _, sub := range query.Branches {
			tables := branchTables(sub)
			for _, tr := range tables {
				if tr.Query != nil {
					checkInner(tr.Query, nested)
				}
			}
			inner := rowScope{tables: slices.Concat(nested.tables, tables), specs: scope.specs}
			for _, e := range slices.Concat(branchExprs(sub), sub.GroupExprs) {
				check(e, inner)
			}
		}
	}
	check = func(e Expr, nested rowScope) {
		walk(e, func(node Expr) bool {
			if len(nested.tables) == 0 && slices.ContainsFunc(br.GroupExprs, func(g Expr) bool { return reflect.DeepEqual(g, node) }) {
				return false
			}
			switch n := node.(type) {
			case SubqueryExpr:
				checkInner(n.Query, nested)
				return false
			case ExistsExpr:
				checkInner(&QueryAST{Branches: []*SelectBranch{n.Query}}, nested)
				return false
			case FuncCallExpr:
				return len(nested.tables) > 0 || !n.aggregates()
			case ColumnRef:
				if nested.has(n) || !scope.has(n) && scope.complete() && (alias(n) >= 0 || len(nested.tables) > 0) {
					return true
				}
				if c := scope.resolve(n); !known[c] && (c.Table == "" || !keyed(c.Table)) {
					rc.add(Refusal{Reason: RefusalOrderSensitive, Column: n.Column})
				}
			}
			return true
		})
	}
	for i, item := range br.Columns {
		if item.Star && !keyed(item.TableStar) {
			rc.add(starRefusal(scope, item.TableStar, known))
		}
		if !groupedItems[i] {
			check(item.Expr, rowScope{})
		}
	}
	check(br.Having, rowScope{})
	for _, w := range br.Windows {
		for _, e := range w.exprs() {
			check(e, rowScope{})
		}
	}
	for _, item := range br.OrderBy {
		if c, ok := item.Expr.(ColumnRef); !ok || alias(c) < 0 {
			check(item.Expr, rowScope{})
		}
	}
}

// starRefusal names the first column of a * that the known ones do not determine.
func starRefusal(scope rowScope, table string, known map[ColumnRef]bool) Refusal {
	out := Refusal{Reason: RefusalOrderSensitive}
	for _, tr := range scope.tables {
		if _, ok := scope.key(tr, known); ok || table != "" && !strings.EqualFold(table, tr.EffectiveName()) {
			continue
		}
		for _, column := range scope.spec(tr).Columns {
			if !known[ColumnRef{Table: tr.EffectiveName(), Column: column}] {
				out.Column = column
				if tr.Query == nil {
					out.Relation = qualifiedReadKey(tr.Schema, tr.Name)
				}
				return out
			}
		}
	}
	return out
}

// orderIsTotal reports whether the ORDER BY that ends a statement tells all of its
// rows apart: by the key that the watch compares them with, or by every column of
// the result.
func orderIsTotal(ast *QueryAST, keyCols []string, specs map[string]RelationSpec) bool {
	br, compound := ast.Branches[0], len(ast.Branches) > 1
	scope := branchScope(br, specs)
	items, columns := map[int]bool{}, map[ColumnRef]bool{}
	for _, c := range orderColumns(ast.OrderBy) {
		// SQLite reads a name here as a result column before it reads it as a table's.
		i := slices.IndexFunc(br.Columns, func(item SelectItem) bool {
			shown, ok := item.Expr.(ColumnRef)
			return c.Table == "" && (strings.EqualFold(item.Alias, c.Column) || compound && item.Alias == "" && ok && strings.EqualFold(shown.Column, c.Column))
		})
		if i >= 0 {
			items[i] = true
			var ok bool
			if c, ok = br.Columns[i].Expr.(ColumnRef); !ok {
				continue
			}
		}
		if c = scope.resolve(c); c.Table != "" && !compound {
			columns[c] = true
		}
	}
	if len(keyCols) > 0 && !slices.ContainsFunc(keyCols, func(key string) bool { return !columns[projectedKey(br, scope, key)] }) {
		return true
	}
	for i, item := range br.Columns {
		c, ok := item.Expr.(ColumnRef)
		if !items[i] && (!ok || !columns[scope.resolve(c)]) {
			return false
		}
	}
	return true
}
