package sqlshape

import (
	"slices"
	"strconv"
	"strings"
)

func checkAST(req AnalyzeRequest, ast *QueryAST, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
	out.BranchCount = len(ast.Branches)
	out.BranchReadRelations = make([][]string, len(ast.Branches))

	if req.Mode == ModeOccurrence {
		checkOccurrenceAST(req, ast, specs, out, rc)
	}
	if req.Mode == ModeChange && len(ast.Branches) > 1 {
		if len(req.Keys) > 0 || slices.Contains(req.On, TransitionUpdated) {
			rc.add(Refusal{Reason: RefusalUnprovable})
		}
	}

	for bi, br := range ast.Branches {
		var branchRels []string
		collectBranchReadKeys(br, &branchRels)
		out.BranchReadRelations[bi] = branchRels
		checkSelectBranch(req, br, nil, specs, catalog, out, rc)
	}

	if len(ast.Branches) > 0 {
		out.ProjectedColumns = projectedNames(ast.Branches[0])
	}

	out.HasLimit = ast.HasLimit
	for _, oi := range ast.OrderBy {
		if col, ok := oi.Expr.(ColumnRef); ok {
			out.OrderByColumns = append(out.OrderByColumns, strings.ToLower(col.Column))
		}
		if len(ast.Branches) > 0 {
			aliases := branchAliases(ast.Branches[0])
			if isClockColumnRef(oi.Expr, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape})
			}
		}
	}

	if req.Mode == ModeChange {
		checkChangeMode(req, ast, specs, out, rc)
	}
}

func checkSelectBranch(req AnalyzeRequest, br *SelectBranch, outerAliases map[string]string, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
	if br == nil {
		return
	}
	aliases := mergeAliases(outerAliases, branchAliases(br))
	checkBranchExpressions(req, br, aliases, specs, out, rc)
	checkBranchQuestionKinds(req, br, aliases, specs, catalog, out, rc)
	checkBranchTargets(req, br, aliases, specs, catalog, out, rc)
	checkBranchCalendar(req, br, specs, catalog, out, rc)

	// Recursively analyze every nested EXISTS subquery with outer + inner scope.
	visitNested := func(e Expr) {
		walkExprShallowExists(e, func(sub *SelectBranch) {
			checkSelectBranch(req, sub, aliases, specs, catalog, out, rc)
		})
	}
	for _, item := range br.Columns {
		visitNested(item.Expr)
	}
	for _, j := range br.Joins {
		visitNested(j.On)
	}
	visitNested(br.Where)
	visitNested(br.Having)
	for _, oi := range br.OrderBy {
		visitNested(oi.Expr)
	}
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

func collectBranchReadKeys(br *SelectBranch, dst *[]string) {
	if br == nil {
		return
	}
	for _, tr := range branchTables(br) {
		key := qualifiedReadKey(tr.Schema, tr.Name)
		if !slices.Contains(*dst, key) {
			*dst = append(*dst, key)
		}
	}
	visit := func(e Expr) {
		walkExprShallowExists(e, func(sub *SelectBranch) {
			collectBranchReadKeys(sub, dst)
		})
	}
	for _, item := range br.Columns {
		visit(item.Expr)
	}
	for _, j := range br.Joins {
		visit(j.On)
	}
	visit(br.Where)
	visit(br.Having)
	for _, oi := range br.OrderBy {
		visit(oi.Expr)
	}
}

func walkExprShallowExists(e Expr, onExists func(*SelectBranch)) {
	if e == nil {
		return
	}
	switch n := e.(type) {
	case ExistsExpr:
		if n.Query != nil {
			onExists(n.Query)
		}
	case UnaryExpr:
		walkExprShallowExists(n.Expr, onExists)
	case BinaryExpr:
		walkExprShallowExists(n.Left, onExists)
		walkExprShallowExists(n.Right, onExists)
	case IsNullExpr:
		walkExprShallowExists(n.Expr, onExists)
	case InListExpr:
		walkExprShallowExists(n.Expr, onExists)
		for _, item := range n.List {
			walkExprShallowExists(item, onExists)
		}
	case BetweenExpr:
		walkExprShallowExists(n.Expr, onExists)
		walkExprShallowExists(n.Low, onExists)
		walkExprShallowExists(n.High, onExists)
	case FuncCallExpr:
		for _, arg := range n.Args {
			walkExprShallowExists(arg, onExists)
		}
		for _, oi := range n.OrderBy {
			walkExprShallowExists(oi.Expr, onExists)
		}
	}
}

func checkOccurrenceAST(req AnalyzeRequest, ast *QueryAST, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	if len(ast.Branches) != 1 {
		rc.add(Refusal{Reason: RefusalOccurrenceShape})
		return
	}
	br := ast.Branches[0]
	if br.From == nil || len(br.Joins) > 0 || br.Distinct || len(br.GroupBy) > 0 || br.Having != nil || len(br.OrderBy) > 0 || br.HasLimit || br.HasOffset || ast.HasLimit || ast.HasOffset || len(ast.OrderBy) > 0 {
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
	if spec.Kind != RelationOccurrence {
		rc.add(Refusal{Reason: RefusalOccurrenceSource, Relation: relName})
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
			out.OccurrenceKeyAdded = true
		}
	}
}

func checkBranchExpressions(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	hasAggregate := false
	for _, item := range br.Columns {
		if item.Star {
			checkStarSnapshotScoped(item.TableStar, aliases, specs, rc)
			continue
		}
		walkExpr(item.Expr, func(e Expr) {
			switch n := e.(type) {
			case ClockKeywordExpr:
				rc.add(Refusal{Reason: RefusalClockDependent})
			case FuncCallExpr:
				if fspec, ok := LookupFunction(n.Name); ok && fspec.Aggregate {
					hasAggregate = true
				}
				checkFuncCallExpr(n, aliases, specs, rc)
			case ColumnRef:
				checkSnapshotScopedRef(n, aliases, specs, rc)
				if isClockColumnRef(n, aliases, specs) && req.Mode != ModeSatisfied {
					rc.add(Refusal{Reason: RefusalTimeShape, Column: n.Column})
				}
			}
		})
	}
	if hasAggregate {
		groupSet := map[string]bool{}
		for _, g := range br.GroupBy {
			groupSet[strings.ToLower(g.Column)] = true
		}
		for _, item := range br.Columns {
			if item.Star {
				continue
			}
			if col, ok := item.Expr.(ColumnRef); ok && !groupSet[strings.ToLower(col.Column)] {
				rc.add(Refusal{Reason: RefusalOrderSensitive, Column: col.Column})
			}
		}
	}
	for _, j := range br.Joins {
		walkExpr(j.On, func(e Expr) {
			if c, ok := e.(ColumnRef); ok {
				checkSnapshotScopedRef(c, aliases, specs, rc)
				if isClockColumnRef(c, aliases, specs) {
					rc.add(Refusal{Reason: RefusalTimeShape, Column: c.Column})
				}
			}
		})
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
				rc.add(Refusal{Reason: RefusalClockDependent})
			case FuncCallExpr:
				checkFuncCallExpr(n, aliases, specs, rc)
			case ColumnRef:
				checkSnapshotScopedRef(n, aliases, specs, rc)
			}
		})
	}
	if br.Having != nil {
		walkExpr(br.Having, func(e Expr) {
			switch n := e.(type) {
			case ClockKeywordExpr:
				rc.add(Refusal{Reason: RefusalClockDependent})
			case FuncCallExpr:
				checkFuncCallExpr(n, aliases, specs, rc)
			case ColumnRef:
				checkSnapshotScopedRef(n, aliases, specs, rc)
				if isClockColumnRef(n, aliases, specs) {
					rc.add(Refusal{Reason: RefusalTimeShape, Column: n.Column})
				}
			}
		})
	}
}

func checkFuncCallExpr(fn FuncCallExpr, aliases map[string]string, specs map[string]RelationSpec, rc *refusalCollector) {
	fspec, ok := LookupFunction(fn.Name)
	if !ok {
		rc.add(Refusal{Reason: RefusalUndeclaredFunction, Function: fn.Name})
		return
	}
	switch fspec.Class {
	case FuncNondeterministic:
		rc.add(Refusal{Reason: RefusalNondeterministic, Function: fn.Name})
		return
	case FuncClockDependent:
		rc.add(Refusal{Reason: RefusalClockDependent, Function: fn.Name})
		return
	case FuncTemporal:
		checkTemporalFunc(fn, rc)
		return
	}
	if fspec.OrderSensitive {
		if fspec.OrderInsensitiveIfInt && len(fn.Args) == 1 && isProvenIntegerExpr(fn.Args[0], aliases, specs) {
			return
		}
		if !orderByCoversUniqueKey(fn.OrderBy, aliases, specs) {
			rc.add(Refusal{Reason: RefusalOrderSensitive, Function: fn.Name})
		}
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

func orderByCoversUniqueKey(orderBy []OrderItem, aliases map[string]string, specs map[string]RelationSpec) bool {
	if len(orderBy) == 0 {
		return false
	}
	orderedCols := map[string]bool{}
	for _, oi := range orderBy {
		if col, ok := oi.Expr.(ColumnRef); ok {
			orderedCols[strings.ToLower(col.Column)] = true
		}
	}
	for _, rel := range aliases {
		spec, ok := specs[rel]
		if !ok {
			continue
		}
		for _, k := range spec.Keys {
			if allColsInSet(k.Columns, orderedCols) {
				return true
			}
		}
	}
	return false
}

func checkBranchQuestionKinds(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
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
			if _, vals, matched := matchColumnEqOrIn(c, alias, rel, "kind", aliases, specs, req.Params); matched {
				for _, v := range vals {
					if v.Type == ParamText && v.Text != "" {
						kinds = append(kinds, v.Text)
						foundKind = true
					}
				}
			}
			if _, vals, matched := matchColumnEqOrIn(c, alias, rel, "id", aliases, specs, req.Params); matched {
				boundIDAttempted = true
				for _, v := range vals {
					out.BoundIDs[rel] = append(out.BoundIDs[rel], v)
					if catalog != nil {
						if resolvedKind, ok := catalog.ResolveIDKind(rel, v); ok && resolvedKind != "" {
							kinds = append(kinds, resolvedKind)
							foundKind = true
						} else {
							rc.add(Refusal{Reason: RefusalTargetUnbound, Relation: rel, Column: "id"})
						}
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

func checkBranchTargets(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
	conjuncts := topLevelConjuncts(br.Where)
	for _, tr := range branchTables(br) {
		rel := qualifiedReadKey(tr.Schema, tr.Name)
		spec, ok := specs[rel]
		if !ok || !spec.RequiresTarget {
			continue
		}
		targetCol := spec.TargetColumn
		if targetCol == "" {
			targetCol = "target"
		}
		alias := tr.EffectiveName()
		var targets []ParamValue
		for _, c := range conjuncts {
			if _, vals, matched := matchColumnEqOrIn(c, alias, rel, targetCol, aliases, specs, req.Params); matched {
				targets = append(targets, vals...)
			}
		}
		if len(targets) == 0 {
			rc.add(Refusal{Reason: RefusalTargetUnbound, Relation: rel, Column: targetCol})
			continue
		}
		out.BoundTargets[rel] = append(out.BoundTargets[rel], targets...)
		if catalog != nil {
			for _, t := range targets {
				res := catalog.CheckTarget(rel, t)
				if !res.Permitted {
					rc.add(Refusal{Reason: RefusalTargetNotPermitted, Relation: rel, Column: targetCol})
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
	if ast.HasLimit {
		if !orderIsTotal(out.OrderByColumns, out.ProjectedColumns, out.KeyColumns) {
			rc.add(Refusal{Reason: RefusalUnstableOrder})
		}
	}
}

func proveKeyUniqueness(br *SelectBranch, keyCols []string, specs map[string]RelationSpec) (bool, KeyStability, KeyDisclosure) {
	keySet := map[string]bool{}
	for _, k := range keyCols {
		keySet[k] = true
	}
	if len(br.GroupBy) > 0 && len(br.GroupBy) == len(keyCols) {
		allMatch := true
		for _, g := range br.GroupBy {
			if !keySet[strings.ToLower(g.Column)] {
				allMatch = false
				break
			}
		}
		if allMatch {
			return true, KeyStable, KeyDisclosureHashed
		}
	}
	tables := branchTables(br)
	if len(tables) == 0 {
		return false, "", ""
	}
	stability := KeyStable
	disclosure := KeyDisclosureRetained
	for _, tr := range tables {
		spec, ok := specs[qualifiedReadKey(tr.Schema, tr.Name)]
		if !ok {
			return false, "", ""
		}
		matched := false
		for _, k := range spec.Keys {
			if len(k.Columns) > 0 && allColsInSet(k.Columns, keySet) {
				matched = true
				if k.Stability == KeyPositional {
					stability = KeyPositional
				}
				if k.Disclosure == KeyDisclosureHashed || k.Disclosure == "" {
					disclosure = KeyDisclosureHashed
				}
				break
			}
		}
		if !matched {
			return false, "", ""
		}
	}
	return true, stability, disclosure
}

func orderIsTotal(orderCols, projectedCols, keyCols []string) bool {
	if len(orderCols) == 0 {
		return false
	}
	orderSet := map[string]bool{}
	for _, c := range orderCols {
		orderSet[c] = true
	}
	if len(keyCols) > 0 && allColsInSet(keyCols, orderSet) {
		return true
	}
	if len(projectedCols) == 0 {
		return false
	}
	return allColsInSet(projectedCols, orderSet)
}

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
	if req.Mode == ModeChange {
		top := topLevelTokens(tokens)
		out.HasLimit = slices.ContainsFunc(top, func(tok Token) bool { return tok.Upper == "LIMIT" })
		if out.HasLimit && !fullSQLOrderIsTotal(top) {
			rc.add(Refusal{Reason: RefusalUnstableOrder})
		}
	}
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

func matchColumnEqOrIn(e Expr, alias, rel, targetCol string, aliases map[string]string, specs map[string]RelationSpec, params []ParamValue) (string, []ParamValue, bool) {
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
			return "", nil, false
		}
		if c, ok := n.Left.(ColumnRef); ok && matchesCol(c) {
			if v, ok := resolveLiteralOrParam(n.Right, params); ok {
				return targetCol, []ParamValue{v}, true
			}
		}
		if c, ok := n.Right.(ColumnRef); ok && matchesCol(c) {
			if v, ok := resolveLiteralOrParam(n.Left, params); ok {
				return targetCol, []ParamValue{v}, true
			}
		}
	case InListExpr:
		if n.Not {
			return "", nil, false
		}
		if c, ok := n.Expr.(ColumnRef); ok && matchesCol(c) {
			var vals []ParamValue
			for _, item := range n.List {
				v, ok := resolveLiteralOrParam(item, params)
				if !ok {
					return "", nil, false
				}
				vals = append(vals, v)
			}
			return targetCol, vals, len(vals) > 0
		}
	}
	return "", nil, false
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

func walkExpr(e Expr, fn func(Expr)) {
	if e == nil {
		return
	}
	fn(e)
	switch n := e.(type) {
	case UnaryExpr:
		walkExpr(n.Expr, fn)
	case BinaryExpr:
		walkExpr(n.Left, fn)
		walkExpr(n.Right, fn)
	case IsNullExpr:
		walkExpr(n.Expr, fn)
	case InListExpr:
		walkExpr(n.Expr, fn)
		for _, item := range n.List {
			walkExpr(item, fn)
		}
	case BetweenExpr:
		walkExpr(n.Expr, fn)
		walkExpr(n.Low, fn)
		walkExpr(n.High, fn)
	case FuncCallExpr:
		for _, arg := range n.Args {
			walkExpr(arg, fn)
		}
		for _, oi := range n.OrderBy {
			walkExpr(oi.Expr, fn)
		}
	case ExistsExpr:
		if n.Query != nil {
			for _, item := range n.Query.Columns {
				walkExpr(item.Expr, fn)
			}
			for _, j := range n.Query.Joins {
				walkExpr(j.On, fn)
			}
			walkExpr(n.Query.Where, fn)
			walkExpr(n.Query.Having, fn)
			for _, oi := range n.Query.OrderBy {
				walkExpr(oi.Expr, fn)
			}
		}
	}
}

func branchHasSubqueryOrAggregate(br *SelectBranch) bool {
	found := false
	check := func(e Expr) {
		walkExpr(e, func(node Expr) {
			switch n := node.(type) {
			case ExistsExpr:
				found = true
			case FuncCallExpr:
				if fspec, ok := LookupFunction(n.Name); ok && fspec.Aggregate {
					found = true
				}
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

func projectedNames(br *SelectBranch) []string {
	var names []string
	for _, item := range br.Columns {
		if item.Star {
			return nil
		}
		if item.Alias != "" {
			names = append(names, strings.ToLower(item.Alias))
		} else if col, ok := item.Expr.(ColumnRef); ok {
			names = append(names, strings.ToLower(col.Column))
		}
	}
	return names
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

func allColsInSet(cols []string, set map[string]bool) bool {
	for _, c := range cols {
		if !set[strings.ToLower(c)] {
			return false
		}
	}
	return len(cols) > 0
}
