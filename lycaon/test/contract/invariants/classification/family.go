// Package classification holds the invariants that keep failure labels honest:
// a specific cause is named only where a typed check established it.
package classification

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"golang.org/x/tools/go/types/typeutil"
)

// Family is the classification rule table.
var Family = invariants.Family{Name: "classification", Invariants: []invariants.Invariant{
	{Name: "coverage-issue-reasons-follow-typed-checks",
		Claim: "Every coverage issue that names a specific reason is built under an errors.Is or errors.As test of its cause.", Anchors: []invariants.Anchor{
			invariants.Decl("internal/projectroot", "CoverageIssue"),
			invariants.Decl("internal/projectroot", "CoverageReasonScreeningIncomplete"),
		}, Check: coverageIssueReasonsFollowTypedChecks},
}}

// Every coverage issue that names a specific reason is built under an
// errors.Is or errors.As test of its cause. Only the declared unclassified
// reason may be reached without one, so an unrecognised error can never be
// reported as a storage, watcher or permission failure.
func coverageIssueReasonsFollowTypedChecks(r *invariants.Run) {
	root := r.TypedPackage("internal/projectroot").Types.Scope()
	issueType, ok := root.Lookup("CoverageIssue").(*types.TypeName)
	if !ok {
		r.Fatalf("projectroot.CoverageIssue is not a type")
	}
	fallback, ok := root.Lookup("CoverageReasonScreeningIncomplete").(*types.Const)
	if !ok {
		r.Fatalf("projectroot.CoverageReasonScreeningIncomplete is not a constant")
	}
	literals := 0
	for _, pkg := range r.TypedPackages("internal", "cmd", "pkg") {
		for _, file := range pkg.Syntax() {
			var stack []ast.Node
			ast.Inspect(file, func(n ast.Node) bool {
				if n == nil {
					stack = stack[:len(stack)-1]
					return true
				}
				stack = append(stack, n)
				lit, ok := n.(*ast.CompositeLit)
				if !ok || !types.Identical(pkg.Info.TypeOf(lit), issueType.Type()) {
					return true
				}
				literals++
				reason := literalReason(pkg, lit)
				switch {
				case reason == nil:
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "a coverage issue must name a constant reason")
				case constant.Compare(reason, token.EQL, fallback.Val()):
				case !underTypedErrorCheck(pkg, stack):
					r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: r.Go().Position(lit.Pos())}, "coverage reason %s is named without an errors.Is or errors.As test of its cause", reason.ExactString())
				}
				return true
			})
		}
	}
	r.Expect(literals, "coverage issue literals")
}

func literalReason(pkg *invariants.TypedPackage, lit *ast.CompositeLit) constant.Value {
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Reason" {
			if tv, ok := pkg.Info.Types[kv.Value]; ok && tv.Value != nil {
				return tv.Value
			}
			return nil
		}
	}
	return nil
}

// underTypedErrorCheck reports whether an enclosing if condition or switch
// case calls errors.Is or errors.As.
func underTypedErrorCheck(pkg *invariants.TypedPackage, stack []ast.Node) bool {
	for i := len(stack) - 2; i >= 0; i-- {
		var conds []ast.Expr
		switch n := stack[i].(type) {
		case *ast.IfStmt:
			if i+1 < len(stack) && stack[i+1] == n.Body {
				conds = []ast.Expr{n.Cond}
			}
		case *ast.CaseClause:
			conds = n.List
		}
		for _, cond := range conds {
			if callsTypedErrorCheck(pkg, cond) {
				return true
			}
		}
	}
	return false
}

func callsTypedErrorCheck(pkg *invariants.TypedPackage, expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || found {
			return !found
		}
		if fn, _ := typeutil.Callee(pkg.Info, call).(*types.Func); fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "errors" && (fn.Name() == "Is" || fn.Name() == "As") {
			found = true
		}
		return !found
	})
	return found
}
