package sqlshape

import "slices"

// rowsHold reports whether every row that a statement returns over a part of the
// records is also a row of its whole answer. More records can take a row away
// only through a sum over them, an order cut short, an outer join, an EXCEPT, or a
// condition that no record matches.
func rowsHold(ast *QueryAST) bool {
	if ast.HasOffset || ast.HasLimit && len(ast.OrderBy) > 0 || slices.Contains(ast.Operators, "EXCEPT") {
		return false
	}
	for _, br := range ast.Branches {
		if !branchRowsHold(br) {
			return false
		}
	}
	return true
}

func branchRowsHold(br *SelectBranch) bool {
	if len(br.GroupBy) > 0 || br.Having != nil || br.HasOffset || br.HasLimit && len(br.OrderBy) > 0 {
		return false
	}
	for _, join := range br.Joins {
		if join.Kind != "INNER" || !conditionHolds(join.On) {
			return false
		}
	}
	for _, item := range br.Columns {
		if !readsOneRow(item.Expr) {
			return false
		}
	}
	return br.Where == nil || conditionHolds(br.Where)
}

// conditionHolds reports whether a condition that is true of some records stays
// true when there are more. An EXISTS does, alone and in AND and OR.
func conditionHolds(e Expr) bool {
	switch n := e.(type) {
	case BinaryExpr:
		if n.Op == "AND" || n.Op == "OR" {
			return conditionHolds(n.Left) && conditionHolds(n.Right)
		}
	case ExistsExpr:
		return !n.Not && n.Query != nil && branchRowsHold(n.Query)
	}
	return readsOneRow(e)
}

// readsOneRow reports whether an expression depends only on the row it is
// evaluated for.
func readsOneRow(e Expr) bool {
	alone := true
	walkExpr(e, func(node Expr) {
		switch n := node.(type) {
		case ExistsExpr:
			alone = false
		case FuncCallExpr:
			if spec, ok := LookupFunction(n.Name); !ok || spec.Aggregate {
				alone = false
			}
		}
	})
	return alone
}
