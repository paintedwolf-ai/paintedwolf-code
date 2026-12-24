package sqlshape

import "strings"

// checkWhereClockUsage validates clock column comparisons (including OR branches)
// and records every admitted ClockComparison for due-time calculation.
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
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: lRel, Column: lSpec.Column})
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
				rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: cspec.Column})
				return
			}
			val, ok := resolveLiteralOrParam(other, req.Params)
			if !ok {
				rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: cspec.Column})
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
		walkExpr(n.Left, func(e Expr) {
			if isClockColumnRef(e, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape})
			}
		})
		walkExpr(n.Right, func(e Expr) {
			if isClockColumnRef(e, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape})
			}
		})
	case UnaryExpr:
		if n.Op == "NOT" {
			checkWhereClockUsage(req, n.Expr, aliases, specs, out, rc)
			return
		}
		walkExpr(n.Expr, func(e Expr) {
			if isClockColumnRef(e, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape})
			}
		})
	default:
		walkExpr(where, func(e Expr) {
			if isClockColumnRef(e, aliases, specs) {
				rc.add(Refusal{Reason: RefusalTimeShape})
			}
		})
	}
}

func checkTemporalFunc(fn FuncCallExpr, rc *refusalCollector) {
	timeIdx := 0
	if fn.Name == "strftime" {
		timeIdx = 1
	}
	if len(fn.Args) <= timeIdx {
		rc.add(Refusal{Reason: RefusalClockDependent, Function: fn.Name})
		return
	}
	lit, ok := fn.Args[timeIdx].(LiteralExpr)
	if !ok {
		rc.add(Refusal{Reason: RefusalUnprovable, Function: fn.Name})
		return
	}
	switch lit.Value.Type {
	case ParamInteger, ParamReal:
	case ParamText:
		if isCurrentTimeSpelling(lit.Value.Text) {
			rc.add(Refusal{Reason: RefusalClockDependent, Function: fn.Name})
			return
		}
	default:
		rc.add(Refusal{Reason: RefusalUnprovable, Function: fn.Name})
		return
	}
	for i := timeIdx + 1; i < len(fn.Args); i++ {
		modLit, ok := fn.Args[i].(LiteralExpr)
		if !ok || modLit.Value.Type != ParamText {
			rc.add(Refusal{Reason: RefusalUnprovable, Function: fn.Name})
			return
		}
		m := strings.ToLower(strings.TrimSpace(modLit.Value.Text))
		if m == "localtime" || m == "utc" {
			rc.add(Refusal{Reason: RefusalClockDependent, Function: fn.Name})
			return
		}
		if !isDeterministicTemporalModifier(m) {
			rc.add(Refusal{Reason: RefusalUnprovable, Function: fn.Name})
			return
		}
	}
}

func checkBranchCalendar(req AnalyzeRequest, br *SelectBranch, specs map[string]RelationSpec, catalog CatalogView, out *Analysis, rc *refusalCollector) {
	for _, tr := range branchTables(br) {
		rel := strings.ToLower(tr.Name)
		spec, ok := specs[rel]
		if !ok || !spec.Generated {
			continue
		}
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
				rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: colName})
				continue
			}
			if colName == "time" {
				if op != "=" {
					rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "time"})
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
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "time"})
		}
		if len(zoneValues) > 1 {
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "zone"})
		}
		out.CalendarPredicates = append(out.CalendarPredicates, preds...)
		if catalog != nil && hasTimeEq && len(zoneValues) <= 1 {
			horizon := req.HorizonDays
			if horizon <= 0 {
				horizon = 400
			}
			if !catalog.HasCalendarDueInstant(preds, horizon) {
				rc.add(Refusal{Reason: RefusalNeverDue, Relation: rel, HorizonDays: horizon})
			}
		}
	}
}
