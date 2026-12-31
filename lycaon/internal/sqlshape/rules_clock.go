package sqlshape

import (
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/hostzone"
)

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
			if val.Type == ParamText {
				text := strings.Trim(val.Text, " \t\n\r\v\f")
				if text != "" {
					var err error
					val, err = parseSQLNumberLiteral(text)
					ok = err == nil
				}
			}
			if !ok || val.Type != ParamInteger && val.Type != ParamReal {
				rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: cspec.Column})
				return
			}
			out.ClockComparisons = append(out.ClockComparisons, ClockComparison{
				Relation: rel,
				Column:   cspec.Column,
				Op:       op,
				Value:    val,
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
			// A comparison and its negation change their answers at the same time.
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

// maxGeneratedTimes is how many times of day one calendar statement may name.
const maxGeneratedTimes = 8

// checkBranchCalendar admits an occurrence statement that names its times of
// day and at most one zone. SQLite applies every other condition to the
// generated rows.
func checkBranchCalendar(req AnalyzeRequest, br *SelectBranch, aliases map[string]string, specs map[string]RelationSpec, out *Analysis, rc *refusalCollector) {
	for _, tr := range branchTables(br) {
		rel := qualifiedReadKey(tr.Schema, tr.Name)
		if !specs[rel].Generated {
			continue
		}
		out.Generated = rel
		if req.Mode != ModeOccurrence {
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel})
		}
		times, zones := map[string]bool{}, map[string]bool{}
		for _, c := range topLevelConjuncts(br.Where) {
			for column, named := range map[string]map[string]bool{"time": times, "zone": zones} {
				_, values, _ := matchColumnEqOrIn(c, tr.EffectiveName(), rel, column, aliases, specs, req.Params)
				for _, value := range values {
					if value.Type != ParamText {
						rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: column})
					}
					named[value.Text] = true
				}
			}
		}
		if len(times) == 0 || len(times) > maxGeneratedTimes {
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "time"})
		}
		if len(zones) > 1 {
			rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "zone"})
		}
		for zone := range zones {
			out.GeneratedZone = zone
			if _, err := time.LoadLocation(hostzone.Resolve(zone)); err != nil || zone == "" {
				rc.add(Refusal{Reason: RefusalTimeShape, Relation: rel, Column: "zone"})
			}
		}
	}
}
