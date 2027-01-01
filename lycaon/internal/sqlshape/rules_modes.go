package sqlshape

import (
	"slices"
	"strings"
)

func checkAST(req AnalyzeRequest, ast *QueryAST, specs map[string]RelationSpec, auth AuthorizerFacts, out *Analysis, rc *refusalCollector) {
	if req.Mode == ModeOccurrence {
		checkOccurrenceAST(req, ast, specs, out, rc)
	}
	if req.Mode == ModeChange && len(ast.Branches) > 1 {
		if len(req.Keys) > 0 || slices.Contains(req.On, TransitionUpdated) {
			rc.add(Refusal{Reason: RefusalUnprovable})
		}
	}

	for _, br := range ast.Branches {
		checkSelectBranch(req, br, nil, specs, auth, out, rc)
	}

	out.RowsHold = rowsHold(ast)
	if len(ast.Branches) > 1 {
		aliases := branchAliases(ast.Branches[0])
		for _, e := range ast.exprs() {
			checkTimelessExpr(e, aliases, specs, rc)
			checkNestedBranches(req, e, nil, specs, auth, out, rc)
		}
	}

	if req.Mode == ModeChange {
		checkChangeMode(req, ast, specs, out, rc)
	}
}

func checkSelectBranch(req AnalyzeRequest, br *SelectBranch, outerAliases map[string]string, specs map[string]RelationSpec, auth AuthorizerFacts, out *Analysis, rc *refusalCollector) {
	if br == nil {
		return
	}
	aliases := mergeAliases(outerAliases, branchAliases(br))
	checkBranchExpressions(req, br, aliases, specs, out, rc)
	checkBranchQuestionKinds(req, br, aliases, specs, auth, out, rc)
	checkBranchCalendar(req, br, aliases, specs, out, rc)

	checkRowChoice(br, aliases, specs, rc)

	for _, e := range branchExprs(br) {
		checkNestedBranches(req, e, aliases, specs, auth, out, rc)
	}
}

// checkNestedBranches analyzes every EXISTS subquery of an expression with the
// tables around it and its own.
func checkNestedBranches(req AnalyzeRequest, e Expr, aliases map[string]string, specs map[string]RelationSpec, auth AuthorizerFacts, out *Analysis, rc *refusalCollector) {
	walk(e, func(node Expr) bool {
		sub, ok := node.(ExistsExpr)
		if ok {
			checkSelectBranch(req, sub.Query, aliases, specs, auth, out, rc)
		}
		return !ok
	})
}

func mergeAliases(outer, inner map[string]string) map[string]string {
	m := make(map[string]string, len(outer)+len(inner))
	for k, v := range outer {
		m[k] = v
	}
	for k, v := range inner {
		m[k] = v
	}
	return m
}

func checkOccurrenceAST(req AnalyzeRequest, ast *QueryAST, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	if len(ast.Branches) != 1 {
		rc.add(Refusal{Reason: RefusalOccurrenceShape})
		return
	}
	br := ast.Branches[0]
	if br.From == nil || len(br.Joins) > 0 || br.Distinct || len(br.GroupBy) > 0 || br.Having != nil || len(br.OrderBy) > 0 || br.Limit != nil {
		rc.add(Refusal{Reason: RefusalOccurrenceShape})
		return
	}
	if branchHasSubqueryOrAggregate(br) {
		rc.add(Refusal{Reason: RefusalOccurrenceShape})
		return
	}
	relName := qualifiedReadKey(br.From.Schema, br.From.Name)
	spec, ok := specs[relName]
	if !ok {
		return
	}
	out.SinceOptions = spec.SinceOptions()
	if spec.Kind != RelationOccurrence {
		rc.add(Refusal{Reason: RefusalOccurrenceSource, Relation: relName})
		return
	}
	if req.Since != "" && !slices.Contains(out.SinceOptions, req.Since) {
		rc.add(Refusal{Reason: RefusalSinceUnsupported, Relation: relName, SinceOptions: out.SinceOptions})
		return
	}
	for _, inp := range spec.RevisionInputs {
		if inp.Contract == ContractObserved {
			rc.add(Refusal{Reason: RefusalOccurrenceSource, Relation: relName})
			return
		}
	}
	if spec.OccurrenceKey != "" && spec.EpochColumn != "" && !projectionHasStar(br) {
		hasSeq := projectsColumn(br, spec.OccurrenceKey)
		hasEpoch := projectsColumn(br, spec.EpochColumn)
		if !hasSeq || !hasEpoch {
			var add []string
			if !hasSeq {
				add = append(add, spec.OccurrenceKey)
			}
			if !hasEpoch {
				add = append(add, spec.EpochColumn)
			}
			prefix := strings.Join(add, ", ") + ", "
			out.EvaluatedSQL = req.SQL[:br.SelectEnd] + " " + prefix + strings.TrimLeft(req.SQL[br.SelectEnd:], " \t\n\r")
		}
	}
}

func checkBranchExpressions(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	for _, item := range br.Columns {
		if item.Star {
			checkStarClock(req, item.TableStar, aliases, specs, rc)
			checkStarSnapshotScoped(item.TableStar, aliases, specs, rc)
			continue
		}
		walkExpr(item.Expr, func(e Expr) {
			switch n := e.(type) {
			case ClockKeywordExpr:
				rc.add(Refusal{Reason: RefusalClockDependent, Function: strings.ToLower(n.Keyword)})
			case FuncCallExpr:
				checkFuncCallExpr(n, rc)
			case ColumnRef:
				checkSnapshotScopedRef(n, aliases, specs, rc)
				if isClockColumnRef(n, aliases, specs) && req.Mode != ModeSatisfied {
					rc.add(Refusal{Reason: RefusalTimeShape, Column: n.Column})
				}
			}
		})
	}
	for _, j := range br.Joins {
		checkTimelessExpr(j.On, aliases, specs, rc)
	}
	for _, g := range br.GroupBy {
		checkSnapshotScopedRef(g, aliases, specs, rc)
		if isClockColumnRef(g, aliases, specs) {
			rc.add(Refusal{Reason: RefusalTimeShape, Column: g.Column})
		}
	}
	if br.Where != nil {
		checkWhereClockUsage(req, br.Where, aliases, specs, out, rc)
		walkExpr(br.Where, func(e Expr) {
			switch n := e.(type) {
			case ClockKeywordExpr:
				rc.add(Refusal{Reason: RefusalClockDependent, Function: strings.ToLower(n.Keyword)})
			case FuncCallExpr:
				checkFuncCallExpr(n, rc)
			case ColumnRef:
				checkSnapshotScopedRef(n, aliases, specs, rc)
			}
		})
	}
	checkTimelessExpr(br.Having, aliases, specs, rc)
	for _, e := range br.exprs() {
		checkTimelessExpr(e, aliases, specs, rc)
	}
}

// checkTimelessExpr refuses an expression whose value changes with the time, or
// that names a row by an ID of one snapshot.
func checkTimelessExpr(expr Expr, aliases map[string]string, specs map[string]RelationSpec, rc *refusalCollector) {
	walkExpr(expr, func(e Expr) {
		switch n := e.(type) {
		case ClockKeywordExpr:
			rc.add(Refusal{Reason: RefusalClockDependent, Function: strings.ToLower(n.Keyword)})
		case FuncCallExpr:
			checkFuncCallExpr(n, rc)
		case ColumnRef:
			checkSnapshotScopedRef(n, aliases, specs, rc)
			if isClockColumnRef(n, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape, Column: n.Column})
			}
		}
	})
}

func checkFuncCallExpr(fn FuncCallExpr, rc *refusalCollector) {
	fspec, ok := LookupFunction(fn.Name)
	if !ok {
		rc.add(Refusal{Reason: RefusalUndeclaredFunction, Function: fn.Name})
		return
	}
	switch fspec.Class {
	case FuncNondeterministic:
		rc.add(Refusal{Reason: RefusalNondeterministic, Function: fn.Name})
	case FuncClockDependent:
		rc.add(Refusal{Reason: RefusalClockDependent, Function: fn.Name})
	case FuncTemporal:
		checkTemporalFunc(fn, rc)
	}
}

func isProvenIntegerExpr(e Expr, aliases map[string]string, specs map[string]RelationSpec) bool {
	switch n := e.(type) {
	case LiteralExpr:
		return n.Value.Type == ParamInteger
	case FuncCallExpr:
		return strings.EqualFold(n.Name, "count")
	case ColumnRef:
		rel := resolveColumnRelation(n, aliases, specs)
		if rel == "" {
			return false
		}
		return slices.Contains(specs[rel].IntegerColumns, strings.ToLower(n.Column))
	default:
		return false
	}
}

func checkBranchQuestionKinds(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, auth AuthorizerFacts, out *Analysis, rc *refusalCollector) {
	conjuncts := topLevelConjuncts(br.Where)
	for _, tr := range branchTables(br) {
		rel := qualifiedReadKey(tr.Schema, tr.Name)
		spec, ok := specs[rel]
		if !ok || !spec.QuestionRelation {
			continue
		}
		alias := tr.EffectiveName()
		var kinds []string
		foundKind := false
		boundIDAttempted := false
		for _, c := range conjuncts {
			if vals, matched := matchColumnEqOrIn(c, alias, rel, "kind", aliases, specs, req.Params); matched {
				for _, v := range vals {
					if v.Type == ParamText && v.Text != "" {
						kinds = append(kinds, v.Text)
						foundKind = true
					}
				}
			}
			if vals, matched := matchColumnEqOrIn(c, alias, rel, "id", aliases, specs, req.Params); matched {
				boundIDAttempted = true
				for _, v := range vals {
					out.BoundIDs[rel] = append(out.BoundIDs[rel], v)
					if auth.IDKinds == nil {
						continue
					}
					if kind, ok := auth.IDKinds[IDKey(rel, v)]; ok {
						kinds = append(kinds, kind)
						foundKind = true
					} else {
						rc.add(Refusal{Reason: RefusalTargetUnbound, Relation: rel, Column: "id"})
					}
				}
			}
		}
		if !foundKind {
			if !boundIDAttempted {
				rc.add(Refusal{Reason: RefusalKindRequired, Relation: rel})
			}
			continue
		}
		for _, k := range kinds {
			if !slices.Contains(out.FixedKinds[rel], k) {
				out.FixedKinds[rel] = append(out.FixedKinds[rel], k)
			}
		}
		whereCols := collectReferencedColumns(br.Where, alias, rel, aliases, specs)
		whereCols = append(whereCols, collectReferencedColumns(br.Having, alias, rel, aliases, specs)...)
		for _, k := range kinds {
			ks, exists := spec.Kinds[k]
			if !exists {
				rc.add(Refusal{Reason: RefusalKindRequired, Relation: rel, Kind: k})
				continue
			}
			for _, col := range whereCols {
				if slices.Contains(ks.InapplicableColumns, col) {
					rc.add(Refusal{
						Reason:   RefusalColumnNotApplicable,
						Relation: rel,
						Column:   col,
						Kind:     k,
					})
				}
			}
		}
	}
}

func checkChangeMode(req AnalyzeRequest, ast *QueryAST, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	if len(req.Keys) == 0 && slices.Contains(req.On, TransitionUpdated) {
		rc.add(Refusal{Reason: RefusalTransitionKey})
		return
	}
	if len(req.Keys) > 0 && len(ast.Branches) == 1 {
		br := ast.Branches[0]
		keyCols := make([]string, len(req.Keys))
		for i, k := range req.Keys {
			keyCols[i] = strings.ToLower(strings.TrimSpace(k))
		}
		out.KeyColumns = keyCols

		aliases := branchAliases(br)
		for _, kc := range keyCols {
			if !projectsColumn(br, kc) {
				// Rows are compared by the key they show.
				rc.add(Refusal{Reason: RefusalTransitionKey, Column: kc})
			}
			for _, rel := range aliases {
				if spec, ok := specs[rel]; ok && slices.Contains(spec.SnapshotScoped, kc) {
					rc.add(Refusal{Reason: RefusalSnapshotScopedID, Relation: rel, Column: kc})
				}
			}
		}
		proven, stability, disclosure := proveKeyUniqueness(br, keyCols, specs)
		if !proven {
			rc.add(Refusal{Reason: RefusalTransitionKey})
		} else {
			out.KeyStability = stability
			out.KeyDisclosure = disclosure
		}
	}
	if ast.Limit != nil && !orderIsTotal(ast, out.KeyColumns, specs) {
		rc.add(Refusal{Reason: RefusalUnstableOrder})
	}
}

func branchTables(br *SelectBranch) []TableRef {
	var out []TableRef
	if br.From != nil {
		out = append(out, *br.From)
	}
	for _, j := range br.Joins {
		out = append(out, j.Table)
	}
	return out
}

func branchAliases(br *SelectBranch) map[string]string {
	m := map[string]string{}
	for _, tr := range branchTables(br) {
		key := qualifiedReadKey(tr.Schema, tr.Name)
		m[tr.EffectiveName()] = key
		m[key] = key
		if tr.Schema != "" && !strings.EqualFold(tr.Schema, "main") {
			m[strings.ToLower(tr.Name)] = key
		}
	}
	return m
}

func resolveColumnRelation(c ColumnRef, aliases map[string]string, specs map[string]RelationSpec) string {
	if c.Table != "" {
		return aliases[strings.ToLower(c.Table)]
	}
	col := strings.ToLower(c.Column)
	var found string
	for _, rel := range aliases {
		spec, ok := specs[rel]
		if !ok {
			continue
		}
		if slices.Contains(spec.Columns, col) || hasClockCol(spec, col) || slices.Contains(spec.SnapshotScoped, col) {
			if found != "" && found != rel {
				return ""
			}
			found = rel
		}
	}
	if found != "" {
		return found
	}
	unique := map[string]bool{}
	for _, rel := range aliases {
		unique[rel] = true
	}
	if len(unique) == 1 {
		for rel := range unique {
			return rel
		}
	}
	return ""
}

func hasClockCol(spec RelationSpec, col string) bool {
	for _, cc := range spec.ClockColumns {
		if strings.EqualFold(cc.Column, col) {
			return true
		}
	}
	return false
}

func lookupClockColumn(e Expr, aliases map[string]string, specs map[string]RelationSpec) (string, ClockColumnSpec, bool) {
	col, ok := e.(ColumnRef)
	if !ok {
		return "", ClockColumnSpec{}, false
	}
	rel := resolveColumnRelation(col, aliases, specs)
	if rel == "" {
		return "", ClockColumnSpec{}, false
	}
	for _, cc := range specs[rel].ClockColumns {
		if strings.EqualFold(cc.Column, col.Column) {
			return rel, cc, true
		}
	}
	return "", ClockColumnSpec{}, false
}

func isClockColumnRef(e Expr, aliases map[string]string, specs map[string]RelationSpec) bool {
	_, _, ok := lookupClockColumn(e, aliases, specs)
	return ok
}

func checkSnapshotScopedRef(c ColumnRef, aliases map[string]string, specs map[string]RelationSpec, rc *refusalCollector) {
	rel := resolveColumnRelation(c, aliases, specs)
	if rel == "" {
		return
	}
	col := strings.ToLower(c.Column)
	if slices.Contains(specs[rel].SnapshotScoped, col) {
		rc.add(Refusal{Reason: RefusalSnapshotScopedID, Relation: rel, Column: col})
	}
}

func checkStarSnapshotScoped(tableStar string, aliases map[string]string, specs map[string]RelationSpec, rc *refusalCollector) {
	for alias, rel := range aliases {
		if tableStar != "" && !strings.EqualFold(alias, tableStar) {
			continue
		}
		if spec, ok := specs[rel]; ok && len(spec.SnapshotScoped) > 0 {
			rc.add(Refusal{Reason: RefusalSnapshotScopedID, Relation: rel, Column: spec.SnapshotScoped[0]})
		}
	}
}

func resolveLiteralOrParam(e Expr, params []ParamValue) (ParamValue, bool) {
	switch n := e.(type) {
	case LiteralExpr:
		return n.Value, true
	case ParamExpr:
		if n.Index >= 0 && n.Index < len(params) {
			return params[n.Index], true
		}
		return ParamValue{}, false
	default:
		return ParamValue{}, false
	}
}

func flipComparisonOp(op string) string {
	switch op {
	case "<":
		return ">"
	case "<=":
		return ">="
	case ">":
		return "<"
	case ">=":
		return "<="
	default:
		return op
	}
}

func topLevelConjuncts(e Expr) []Expr {
	if e == nil {
		return nil
	}
	if bin, ok := e.(BinaryExpr); ok && bin.Op == "AND" {
		return append(topLevelConjuncts(bin.Left), topLevelConjuncts(bin.Right)...)
	}
	return []Expr{e}
}

func matchColumnEqOrIn(e Expr, alias, rel, targetCol string, aliases map[string]string, specs map[string]RelationSpec, params []ParamValue) ([]ParamValue, bool) {
	matchesCol := func(c ColumnRef) bool {
		if !strings.EqualFold(c.Column, targetCol) {
			return false
		}
		if c.Table != "" {
			return strings.EqualFold(c.Table, alias) || strings.EqualFold(c.Table, rel)
		}
		resolved := resolveColumnRelation(c, aliases, specs)
		return resolved == "" || resolved == rel
	}
	switch n := e.(type) {
	case BinaryExpr:
		if n.Op != "=" {
			return nil, false
		}
		if c, ok := n.Left.(ColumnRef); ok && matchesCol(c) {
			if v, ok := resolveLiteralOrParam(n.Right, params); ok {
				return []ParamValue{v}, true
			}
		}
		if c, ok := n.Right.(ColumnRef); ok && matchesCol(c) {
			if v, ok := resolveLiteralOrParam(n.Left, params); ok {
				return []ParamValue{v}, true
			}
		}
	case InListExpr:
		if n.Not {
			return nil, false
		}
		if c, ok := n.Expr.(ColumnRef); ok && matchesCol(c) {
			var vals []ParamValue
			for _, item := range n.List {
				v, ok := resolveLiteralOrParam(item, params)
				if !ok {
					return nil, false
				}
				vals = append(vals, v)
			}
			return vals, len(vals) > 0
		}
	}
	return nil, false
}

func collectReferencedColumns(e Expr, alias, rel string, aliases map[string]string, specs map[string]RelationSpec) []string {
	var cols []string
	walkExpr(e, func(node Expr) {
		c, ok := node.(ColumnRef)
		if !ok {
			return
		}
		if c.Table != "" && !strings.EqualFold(c.Table, alias) && !strings.EqualFold(c.Table, rel) {
			return
		}
		resolved := resolveColumnRelation(c, aliases, specs)
		if resolved == "" || resolved == rel {
			col := strings.ToLower(c.Column)
			if !slices.Contains(cols, col) {
				cols = append(cols, col)
			}
		}
	})
	return cols
}

// walk visits an expression and what it contains, and leaves out the inside of a
// node for which visit returns false.
func walk(e Expr, visit func(Expr) bool) {
	if e == nil || !visit(e) {
		return
	}
	switch n := e.(type) {
	case UnaryExpr:
		walk(n.Expr, visit)
	case BinaryExpr:
		walk(n.Left, visit)
		walk(n.Right, visit)
	case IsNullExpr:
		walk(n.Expr, visit)
	case InListExpr:
		walk(n.Expr, visit)
		for _, item := range n.List {
			walk(item, visit)
		}
	case BetweenExpr:
		walk(n.Expr, visit)
		walk(n.Low, visit)
		walk(n.High, visit)
	case FuncCallExpr:
		for _, arg := range n.Args {
			walk(arg, visit)
		}
		for _, oi := range n.OrderBy {
			walk(oi.Expr, visit)
		}
		walk(n.Filter, visit)
		if n.Over != nil {
			for _, e := range n.Over.exprs() {
				walk(e, visit)
			}
		}
	case PartsExpr:
		for _, part := range n.Parts {
			walk(part, visit)
		}
	case SubqueryExpr:
		for _, br := range n.Query.Branches {
			for _, inner := range branchExprs(br) {
				walk(inner, visit)
			}
		}
	case ExistsExpr:
		for _, inner := range branchExprs(n.Query) {
			walk(inner, visit)
		}
	}
}

func walkExpr(e Expr, fn func(Expr)) {
	walk(e, func(node Expr) bool {
		fn(node)
		return true
	})
}

// branchExprs lists every expression of one SELECT, except its GROUP BY columns.
func branchExprs(br *SelectBranch) []Expr {
	var out []Expr
	for _, item := range br.Columns {
		out = append(out, item.Expr)
	}
	for _, j := range br.Joins {
		out = append(out, j.On)
	}
	for _, w := range br.Windows {
		out = append(out, w.exprs()...)
	}
	return append(append(out, br.Where, br.Having), br.exprs()...)
}

func (w *Window) exprs() []Expr {
	return append(slices.Clone(w.Partition), RowOrder{OrderBy: w.OrderBy}.exprs()...)
}

func (o RowOrder) exprs() []Expr {
	var out []Expr
	for _, item := range o.OrderBy {
		out = append(out, item.Expr)
	}
	return append(out, o.Limit, o.Offset)
}

func branchHasSubqueryOrAggregate(br *SelectBranch) bool {
	found := false
	check := func(e Expr) {
		walkExpr(e, func(node Expr) {
			switch n := node.(type) {
			case ExistsExpr:
				found = true
			case FuncCallExpr:
				found = found || n.aggregates()
			}
		})
	}
	for _, item := range br.Columns {
		check(item.Expr)
	}
	check(br.Where)
	check(br.Having)
	return found
}

func projectionHasStar(br *SelectBranch) bool {
	for _, item := range br.Columns {
		if item.Star {
			return true
		}
	}
	return false
}

// projectsColumn reports whether the result shows column under its own name.
func projectsColumn(br *SelectBranch, column string) bool {
	return slices.ContainsFunc(br.Columns, func(item SelectItem) bool {
		if item.Star || item.TableStar != "" {
			return true
		}
		col, ok := item.Expr.(ColumnRef)
		return ok && strings.EqualFold(col.Column, column) && (item.Alias == "" || strings.EqualFold(item.Alias, column))
	})
}

func checkStarClock(req AnalyzeRequest, table string, aliases map[string]string, specs map[string]RelationSpec, rc *refusalCollector) {
	for alias, rel := range aliases {
		if clocks := specs[rel].ClockColumns; req.Mode != ModeSatisfied && len(clocks) > 0 && (table == "" || strings.EqualFold(table, alias)) {
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: clocks[0].Column})
		}
	}
}
