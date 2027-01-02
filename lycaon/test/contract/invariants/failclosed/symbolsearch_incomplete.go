package failclosed

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const symbolSearchDir = "internal/symbolsearch"

// symbolsearchIncompleteFollowsGaps enforces that symbol search completeness
// comes solely from Coverage gaps (never a second stored bool that can disagree)
// and that no Result literal marks a pass partial without carrying Coverage.
func symbolsearchIncompleteFollowsGaps(r *invariants.Run) {
	pkg := r.TypedPackage(symbolSearchDir)
	resObj, ok := pkg.Types.Scope().Lookup("Result").(*types.TypeName)
	if !ok {
		r.Fatalf("%s.Result is not a type", symbolSearchDir)
	}
	resStruct, ok := resObj.Type().Underlying().(*types.Struct)
	if !ok {
		r.Fatalf("%s.Result is not a struct", symbolSearchDir)
	}
	for i := range resStruct.NumFields() {
		f := resStruct.Field(i)
		if f.Name() == "Incomplete" {
			r.ReportAt(f.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "Result.Incomplete"}, "symbolsearch.Result must derive Incomplete() from Coverage gaps, not store a second Incomplete field")
		}
	}
	if meth, _, _ := types.LookupFieldOrMethod(resObj.Type(), false, pkg.Types, "Incomplete"); meth == nil {
		r.ReportAt(resObj.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "Result.IncompleteMethod"}, "symbolsearch.Result must expose Incomplete() derived from Coverage gaps")
	}
	if runObj, ok := pkg.Types.Scope().Lookup("symbolSearchRun").(*types.TypeName); ok {
		if runStruct, ok := runObj.Type().Underlying().(*types.Struct); ok {
			for i := range runStruct.NumFields() {
				f := runStruct.Field(i)
				if f.Name() == "incomplete" {
					r.ReportAt(f.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "symbolSearchRun.incomplete"}, "symbolSearchRun must derive completeness from coverage gaps, not store a second incomplete bool")
				}
			}
		}
	}
	for _, file := range pkg.Syntax() {
		if ast.IsGenerated(file) {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			lit, ok := n.(*ast.CompositeLit)
			if !ok {
				return true
			}
			if !types.Identical(pkg.Info.TypeOf(lit), resObj.Type()) {
				return true
			}
			hasCoverage := false
			hasPartialTrue := false
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				key, ok := kv.Key.(*ast.Ident)
				if !ok {
					continue
				}
				switch key.Name {
				case "Coverage":
					hasCoverage = true
				case "Passes":
					ast.Inspect(kv.Value, func(pn ast.Node) bool {
						pkv, ok := pn.(*ast.KeyValueExpr)
						if !ok {
							return true
						}
						pkey, ok := pkv.Key.(*ast.Ident)
						if !ok || pkey.Name != "Partial" {
							return true
						}
						if val, ok := pkv.Value.(*ast.Ident); ok && val.Name == "true" {
							hasPartialTrue = true
						}
						return true
					})
				}
			}
			if hasPartialTrue && !hasCoverage {
				r.ReportAt(lit.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: "Result.PartialWithoutCoverage"}, "partial symbolsearch.Result must carry Coverage gaps")
			}
			return true
		})
	}
}
