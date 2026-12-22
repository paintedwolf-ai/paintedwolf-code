package sqlshape

import (
	"fmt"
	"slices"
	"strings"
)

func checkAST(req AnalyzeRequest, ast *QueryAST, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
	out.BranchCount = len(ast.Branches)
	out.BranchReadRelations = make([][]string, len(ast.Branches))

	// Occurrence mode checks.
	if req.Mode == ModeOccurrence {
		checkOccurrenceAST(req, ast, specs, out, rc)
	}

	// Change mode compound checks: keyed/updated cannot span UNION ALL.
	if req.Mode == ModeChange && len(ast.Branches) > 1 {
		if len(req.Keys) > 0 || slices.Contains(req.On, TransitionUpdated) {
			rc.add(Refusal{Reason: RefusalUnprovable, Detail: "keyed change watches require a single SELECT"})
		}
	}

	for bi, br := range ast.Branches {
		aliases := branchAliases(br)
		var branchRels []string
		for _, tr := range branchTables(br) {
			name := strings.ToLower(tr.Name)
			if !slices.Contains(branchRels, name) {
				branchRels = append(branchRels, name)
			}
		}
		out.BranchReadRelations[bi] = branchRels

		// Check expressions for functions, clock columns, snapshot_scoped IDs, aggregates.
		checkBranchExpressions(req, br, aliases, specs, catalog, out, rc)

		// Question relation kind fixing & column applicability.
		checkBranchQuestionKinds(req, br, aliases, specs, catalog, out, rc)

		// Named-target relations (e.g. endpoint_readiness).
		checkBranchTargets(req, br, aliases, specs, catalog, out, rc)

		// Generated calendar shape & never_due check.
		checkBranchCalendar(req, br, aliases, specs, catalog, out, rc)
	}

	// Projected columns from branch 0.
	if len(ast.Branches) > 0 {
		out.ProjectedColumns = projectedNames(ast.Branches[0])
	}

	// Outer ORDER BY / LIMIT checks.
	out.HasLimit = ast.HasLimit
	for _, oi := range ast.OrderBy {
		if col, ok := oi.Expr.(ColumnRef); ok {
			out.OrderByColumns = append(out.OrderByColumns, strings.ToLower(col.Column))
		}
		// Ordering by a clock column is refused with time_shape.
		if len(ast.Branches) > 0 {
			aliases := branchAliases(ast.Branches[0])
			if isClockColumnRef(oi.Expr, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape, Detail: "ORDER BY clock column is not allowed"})
			}
		}
	}

	// Change mode key uniqueness, stability, and LIMIT order stability.
	if req.Mode == ModeChange {
		checkChangeMode(req, ast, specs, out, rc)
	}
}

func checkOccurrenceAST(req AnalyzeRequest, ast *QueryAST, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	if len(ast.Branches) != 1 {
		rc.add(Refusal{Reason: RefusalOccurrenceShape, Detail: "compound queries are not allowed in occurrence mode"})
		return
	}
	br := ast.Branches[0]
	if br.From == nil || len(br.Joins) > 0 || br.Distinct || len(br.GroupBy) > 0 || br.Having != nil || len(br.OrderBy) > 0 || br.HasLimit || br.HasOffset || ast.HasLimit || ast.HasOffset || len(ast.OrderBy) > 0 {
		rc.add(Refusal{Reason: RefusalOccurrenceShape, Detail: "occurrence mode requires a single SELECT over one relation without joins, DISTINCT, GROUP BY, ORDER BY, or LIMIT"})
		return
	}
	if branchHasSubqueryOrAggregate(br) {
		rc.add(Refusal{Reason: RefusalOccurrenceShape, Detail: "occurrence mode does not allow subqueries or aggregates"})
		return
	}
	relName := strings.ToLower(br.From.Name)
	spec, ok := specs[relName]
	if !ok {
		return
	}
	if spec.Kind != RelationOccurrence {
		rc.add(Refusal{Reason: RefusalOccurrenceSource, Relation: relName, Detail: "relation is not an occurrence relation"})
		return
	}
	for _, inp := range spec.RevisionInputs {
		if inp.Contract == ContractObserved {
			rc.add(Refusal{Reason: RefusalOccurrenceSource, Relation: relName, Detail: "occurrence mode cannot read an observed source"})
			return
		}
	}
	// Augment projection with occurrence_key (seq) and epoch when omitted.
	if spec.OccurrenceKey != "" && spec.EpochColumn != "" && !projectionHasStar(br) {
		hasSeq := projectionHasColumn(br, spec.OccurrenceKey)
		hasEpoch := projectionHasColumn(br, spec.EpochColumn)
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

func checkBranchExpressions(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
	hasAggregate := false
	// Walk projections
	for _, item := range br.Columns {
		if item.Star {
			checkStarSnapshotScoped(item.TableStar, aliases, specs, rc)
			continue
		}
		walkExpr(item.Expr, func(e Expr) {
			switch n := e.(type) {
			case ClockKeywordExpr:
				rc.add(Refusal{Reason: RefusalClockDependent, Detail: n.Keyword})
			case FuncCallExpr:
				if fspec, ok := LookupFunction(n.Name); ok && fspec.Aggregate {
					hasAggregate = true
				}
				checkFuncCallExpr(n, aliases, specs, rc)
			case ColumnRef:
				checkSnapshotScopedRef(n, aliases, specs, rc)
				if isClockColumnRef(n, aliases, specs) && req.Mode != ModeSatisfied {
					rc.add(Refusal{Reason: RefusalTimeShape, Column: n.Column, Detail: "clock columns may only be projected in satisfied mode"})
				}
			}
		})
	}
	// Check bare columns accompanying an aggregate without GROUP BY.
	if hasAggregate {
		groupSet := map[string]bool{}
		for _, g := range br.GroupBy {
			groupSet[strings.ToLower(g.Column)] = true
		}
		for _, item := range br.Columns {
			if item.Star {
				continue
			}
			if col, ok := item.Expr.(ColumnRef); ok {
				if !groupSet[strings.ToLower(col.Column)] {
					rc.add(Refusal{Reason: RefusalOrderSensitive, Column: col.Column, Detail: "bare column accompanies an aggregate"})
				}
			}
		}
	}
	// Walk JOIN ON clauses (clock column in join is refused with time_shape)
	for _, j := range br.Joins {
		walkExpr(j.On, func(e Expr) {
			if c, ok := e.(ColumnRef); ok {
				checkSnapshotScopedRef(c, aliases, specs, rc)
				if isClockColumnRef(c, aliases, specs) {
					rc.add(Refusal{Reason: RefusalTimeShape, Column: c.Column, Detail: "clock column cannot be used in JOIN ON"})
				}
			}
		})
	}
	// Walk GROUP BY (clock column in GROUP BY is refused with time_shape)
	for _, g := range br.GroupBy {
		checkSnapshotScopedRef(g, aliases, specs, rc)
		if isClockColumnRef(g, aliases, specs) {
			rc.add(Refusal{Reason: RefusalTimeShape, Column: g.Column, Detail: "clock column cannot be used in GROUP BY"})
		}
	}
	// Walk WHERE
	if br.Where != nil {
		checkWhereClockUsage(req, br.Where, aliases, specs, out, rc)
		walkExpr(br.Where, func(e Expr) {
			switch n := e.(type) {
			case ClockKeywordExpr:
				rc.add(Refusal{Reason: RefusalClockDependent, Detail: n.Keyword})
			case FuncCallExpr:
				checkFuncCallExpr(n, aliases, specs, rc)
			case ColumnRef:
				checkSnapshotScopedRef(n, aliases, specs, rc)
			}
		})
	}
	// Walk HAVING
	if br.Having != nil {
		walkExpr(br.Having, func(e Expr) {
			switch n := e.(type) {
			case ClockKeywordExpr:
				rc.add(Refusal{Reason: RefusalClockDependent, Detail: n.Keyword})
			case FuncCallExpr:
				checkFuncCallExpr(n, aliases, specs, rc)
			case ColumnRef:
				checkSnapshotScopedRef(n, aliases, specs, rc)
				if isClockColumnRef(n, aliases, specs) {
					rc.add(Refusal{Reason: RefusalTimeShape, Column: n.Column, Detail: "clock column cannot be used in HAVING"})
				}
			}
		})
	}
	_ = catalog
}

func checkWhereClockUsage(req AnalyzeRequest, where Expr, aliases map[string]string, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	switch n := where.(type) {
	case BinaryExpr:
		if n.Op == "AND" || n.Op == "OR" {
			checkWhereClockUsage(req, n.Left, aliases, specs, out, rc)
			checkWhereClockUsage(req, n.Right, aliases, specs, out, rc)
			return
		}
		lRel, lSpec, lOK := lookupClockColumn(n.Left, aliases, specs)
		rRel, rSpec, rOK := lookupClockColumn(n.Right, aliases, specs)
		if lOK && rOK {
			rc.add(Refusal{Reason: RefusalTimeShape, Column: lSpec.Column, Detail: "clock column cannot be compared with another clock column"})
			return
		}
		if lOK || rOK {
			op := n.Op
			other := n.Right
			rel, cspec := lRel, lSpec
			if rOK {
				rel, cspec = rRel, rSpec
				other = n.Left
				op = flipComparisonOp(op)
			}
			if op != ">=" && op != ">" && op != "<" && op != "<=" {
				rc.add(Refusal{Reason: RefusalTimeShape, Column: cspec.Column, Detail: "clock column requires >=, >, <, or <= comparison"})
				return
			}
			val, ok := resolveLiteralOrParam(other, req.Params)
			if !ok {
				rc.add(Refusal{Reason: RefusalTimeShape, Column: cspec.Column, Detail: "clock column must be compared with a literal or bound parameter"})
				return
			}
			out.ClockComparisons = append(out.ClockComparisons, ClockComparison{
				Relation:            rel,
				Column:              cspec.Column,
				Op:                  op,
				Value:               val,
				Clock:               cspec.Clock,
				StoredInstantColumn: cspec.StoredInstantColumn,
			})
			return
		}
		// If a clock column appears nested inside arithmetic/expression, refuse time_shape.
		walkExpr(n.Left, func(e Expr) {
			if isClockColumnRef(e, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape, Detail: "clock column inside expression is not allowed"})
			}
		})
		walkExpr(n.Right, func(e Expr) {
			if isClockColumnRef(e, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape, Detail: "clock column inside expression is not allowed"})
			}
		})
	case UnaryExpr:
		if n.Op == "NOT" {
			checkWhereClockUsage(req, n.Expr, aliases, specs, out, rc)
			return
		}
		walkExpr(n.Expr, func(e Expr) {
			if isClockColumnRef(e, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape, Detail: "clock column inside unary expression is not allowed"})
			}
		})
	default:
		walkExpr(where, func(e Expr) {
			if isClockColumnRef(e, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape, Detail: "clock column must appear in a >=, >, <, or <= comparison"})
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
			rc.add(Refusal{Reason: RefusalOrderSensitive, Function: fn.Name, Detail: "order-sensitive aggregate requires in-aggregate ORDER BY over a unique key"})
		}
	}
}

func checkTemporalFunc(fn FuncCallExpr, rc *refusalCollector) {
	// strftime(format, time-value, modifiers...) has format at index 0, time-value at index 1.
	timeIdx := 0
	if fn.Name == "strftime" {
		timeIdx = 1
	}
	if len(fn.Args) <= timeIdx {
		rc.add(Refusal{Reason: RefusalClockDependent, Function: fn.Name, Detail: "omitted time value reads current clock"})
		return
	}
	tv := fn.Args[timeIdx]
	lit, ok := tv.(LiteralExpr)
	if !ok {
		rc.add(Refusal{Reason: RefusalUnprovable, Function: fn.Name, Detail: "temporal time value must be a literal"})
		return
	}
	switch lit.Value.Type {
	case ParamInteger, ParamReal:
		// numeric literal is deterministic
	case ParamText:
		if isCurrentTimeSpelling(lit.Value.Text) {
			rc.add(Refusal{Reason: RefusalClockDependent, Function: fn.Name, Detail: "'now' reads current clock"})
			return
		}
	default:
		rc.add(Refusal{Reason: RefusalUnprovable, Function: fn.Name, Detail: "temporal time value must be a numeric or string literal"})
		return
	}
	// Check modifiers.
	for i := timeIdx + 1; i < len(fn.Args); i++ {
		modLit, ok := fn.Args[i].(LiteralExpr)
		if !ok || modLit.Value.Type != ParamText {
			rc.add(Refusal{Reason: RefusalUnprovable, Function: fn.Name, Detail: "temporal modifier must be a string literal"})
			return
		}
		m := strings.ToLower(strings.TrimSpace(modLit.Value.Text))
		if m == "localtime" || m == "utc" {
			rc.add(Refusal{Reason: RefusalClockDependent, Function: fn.Name, Detail: fmt.Sprintf("modifier %q depends on host time zone", m)})
			return
		}
		if !isDeterministicTemporalModifier(m) {
			rc.add(Refusal{Reason: RefusalUnprovable, Function: fn.Name, Detail: fmt.Sprintf("modifier %q is not in deterministic modifier set", m)})
			return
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
		spec := specs[rel]
		return slices.Contains(spec.IntegerColumns, strings.ToLower(n.Column))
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
		rel := strings.ToLower(tr.Name)
		spec, ok := specs[rel]
		if !ok || !spec.QuestionRelation {
			continue
		}
		alias := tr.EffectiveName()
		var kinds []string
		foundKind := false
		boundIDAttempted := false
		for _, c := range conjuncts {
			if col, vals, matched := matchColumnEqOrIn(c, alias, rel, "kind", aliases, specs, req.Params); matched {
				_ = col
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
							rc.add(Refusal{Reason: RefusalTargetUnbound, Relation: rel, Detail: "no visible row matches bound id"})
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
		// Check column_not_applicable on WHERE and HAVING predicates.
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
						Detail:   fmt.Sprintf("column %q is not applicable to kind %q", col, k),
					})
				}
			}
		}
	}
}

func checkBranchTargets(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
	conjuncts := topLevelConjuncts(br.Where)
	for _, tr := range branchTables(br) {
		rel := strings.ToLower(tr.Name)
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
					rc.add(Refusal{Reason: RefusalTargetNotPermitted, Relation: rel, Detail: res.Detail})
				}
			}
		}
	}
}

func checkBranchCalendar(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
	for _, tr := range branchTables(br) {
		rel := strings.ToLower(tr.Name)
		spec, ok := specs[rel]
		if !ok || !spec.Generated {
			continue
		}
		// Calendar requires named `time = <lit|param>` (never a range) and at most one `zone`.
		conjuncts := topLevelConjuncts(br.Where)
		hasTimeEq := false
		zoneValues := map[string]bool{}
		var preds []CalendarPredicate
		for _, c := range conjuncts {
			bin, ok := c.(BinaryExpr)
			if !ok {
				continue
			}
			col, isCol := bin.Left.(ColumnRef)
			other := bin.Right
			op := bin.Op
			if !isCol {
				if rc2, ok2 := bin.Right.(ColumnRef); ok2 {
					col = rc2
					other = bin.Left
					op = flipComparisonOp(op)
					isCol = true
				}
			}
			if !isCol {
				continue
			}
			colName := strings.ToLower(col.Column)
			val, valOK := resolveLiteralOrParam(other, req.Params)
			if !valOK {
				rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: colName, Detail: "calendar predicate requires literal or bound parameter"})
				continue
			}
			if colName == "time" {
				if op != "=" {
					rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "time", Detail: "calendar time must be named with =, never a range"})
					continue
				}
				hasTimeEq = true
			}
			if colName == "zone" && op == "=" && val.Type == ParamText {
				zoneValues[val.Text] = true
			}
			preds = append(preds, CalendarPredicate{Column: colName, Op: op, Value: val})
		}
		if !hasTimeEq {
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "time", Detail: "calendar requires an explicit time = 'HH:MM' predicate"})
		}
		if len(zoneValues) > 1 {
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "zone", Detail: "calendar allows at most one zone"})
		}
		out.CalendarPredicates = append(out.CalendarPredicates, preds...)
		if catalog != nil && hasTimeEq && len(zoneValues) <= 1 {
			horizon := req.HorizonDays
			if horizon <= 0 {
				horizon = 400
			}
			if !catalog.HasCalendarDueInstant(preds, horizon) {
				rc.add(Refusal{Reason: RefusalNeverDue, Relation: rel, Detail: fmt.Sprintf("no matching calendar instant within %d days", horizon)})
			}
		}
	}
}

func checkChangeMode(req AnalyzeRequest, ast *QueryAST, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	if len(req.Keys) == 0 && slices.Contains(req.On, TransitionUpdated) {
		rc.add(Refusal{Reason: RefusalTransitionKey, Detail: "updated transition requires --key"})
		return
	}
	if len(req.Keys) > 0 && len(ast.Branches) == 1 {
		br := ast.Branches[0]
		keyCols := make([]string, len(req.Keys))
		for i, k := range req.Keys {
			keyCols[i] = strings.ToLower(strings.TrimSpace(k))
		}
		out.KeyColumns = keyCols

		// Reject snapshot_scoped IDs in --key.
		aliases := branchAliases(br)
		for _, kc := range keyCols {
			for _, rel := range aliases {
				if spec, ok := specs[rel]; ok && slices.Contains(spec.SnapshotScoped, kc) {
					rc.add(Refusal{Reason: RefusalSnapshotScopedID, Relation: rel, Column: kc})
				}
			}
		}

		// Prove key uniqueness:
		// 1) GROUP BY exactly on key columns; OR
		// 2) key contains a catalog unique key of EVERY relation in FROM + JOIN.
		proven, stability, disclosure := proveKeyUniqueness(br, keyCols, specs)
		if !proven {
			rc.add(Refusal{Reason: RefusalTransitionKey, Detail: "key columns are not proven unique in the result"})
		} else {
			out.KeyStability = stability
			out.KeyDisclosure = disclosure
		}
	}

	// LIMIT in change mode needs total order over projected columns (or unique key when keyed).
	if ast.HasLimit {
		if !orderIsTotal(out.OrderByColumns, out.ProjectedColumns, out.KeyColumns) {
			rc.add(Refusal{Reason: RefusalUnstableOrder, Detail: "LIMIT in change mode requires ORDER BY covering all projected columns or a proven unique key"})
		}
	}
}

func proveKeyUniqueness(br *SelectBranch, keyCols []string, specs map[string]RelationSpec) (bool, KeyStability, KeyDisclosure) {
	keySet := map[string]bool{}
	for _, k := range keyCols {
		keySet[k] = true
	}
	// Check exact GROUP BY on key columns.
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
	// Check that key contains a declared unique key of EVERY table in FROM + JOIN.
	tables := branchTables(br)
	if len(tables) == 0 {
		return false, "", ""
	}
	stability := KeyStable
	disclosure := KeyDisclosureRetained
	for _, tr := range tables {
		spec, ok := specs[strings.ToLower(tr.Name)]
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

// checkFullSQL applies full-SQL checks when ParseStrict declined (CTEs, windows,
// correlated subqueries, INTERSECT/EXCEPT, etc. in satisfied or keyless change mode).
func checkFullSQL(req AnalyzeRequest, tokens []Token, specs map[string]RelationSpec, catalog CatalogView, readCols map[string]map[string]bool, out *Analysis, rc *refusalCollector) {
	// Snapshot-scoped columns in authorizer read set.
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
	// Detect top-level LIMIT without ORDER BY in change mode.
	if req.Mode == ModeChange {
		hasLimit, hasOrder := scanTopLevelLimitOrder(tokens)
		out.HasLimit = hasLimit
		if hasLimit && !hasOrder {
			rc.add(Refusal{Reason: RefusalUnstableOrder, Detail: "LIMIT in change mode requires total ORDER BY"})
		}
	}
	_ = catalog
}

func scanTopLevelLimitOrder(tokens []Token) (hasLimit, hasOrder bool) {
	depth := 0
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		if tok.Raw == "(" {
			depth++
			continue
		}
		if tok.Raw == ")" {
			if depth > 0 {
				depth--
			}
			continue
		}
		if depth != 0 || tok.Kind != TokIdent {
			continue
		}
		if tok.Upper == "LIMIT" {
			hasLimit = true
		}
		if tok.Upper == "ORDER" && i+1 < len(tokens) && tokens[i+1].Upper == "BY" {
			hasOrder = true
		}
	}
	return hasLimit, hasOrder
}

// --- Small AST helpers ---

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
		rel := strings.ToLower(tr.Name)
		m[tr.EffectiveName()] = rel
		m[rel] = rel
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
	// If single relation in branch, default to it.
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
	spec := specs[rel]
	for _, cc := range spec.ClockColumns {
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
	spec := specs[rel]
	col := strings.ToLower(c.Column)
	if slices.Contains(spec.SnapshotScoped, col) {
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
			walkExpr(n.Query.Where, fn)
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

func projectionHasColumn(br *SelectBranch, name string) bool {
	for _, item := range br.Columns {
		if strings.EqualFold(item.Alias, name) {
			return true
		}
		if col, ok := item.Expr.(ColumnRef); ok && strings.EqualFold(col.Column, name) {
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

func allColsInSet(cols []string, set map[string]bool) bool {
	for _, c := range cols {
		if !set[strings.ToLower(c)] {
			return false
		}
	}
	return len(cols) > 0
}
