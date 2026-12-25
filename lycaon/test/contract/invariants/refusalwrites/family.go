// Package refusalwrites holds the contract that a refusal is changed only by
// the function that made it or as a copy.
package refusalwrites

import (
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const refusalPackage = "internal/toolrejection"

// Family is the rule table for writes into refusals.
var Family = invariants.Family{Name: "refusalwrites", Invariants: []invariants.Invariant{{
	Name:    "refusals-are-changed-only-as-copies",
	Claim:   "A function writes facts only into a refusal it made or cloned, because whoever raised or keeps the other one still reads it.",
	Anchors: []invariants.Anchor{invariants.Decl(refusalPackage, "ToolReject"), invariants.Func(refusalPackage, "Amend")},
	Check: func(r *invariants.Run) {
		rejectPkg := r.TypedPackage(refusalPackage).Types
		reject := rejectPkg.Scope().Lookup("ToolReject").Type().(*types.Named)
		reaches := map[*types.Package]bool{rejectPkg: true}
		var importsRefusal func(*types.Package) bool
		importsRefusal = func(tp *types.Package) bool {
			if seen, ok := reaches[tp]; ok {
				return seen
			}
			reaches[tp] = false
			for _, imp := range tp.Imports() {
				if importsRefusal(imp) {
					reaches[tp] = true
					return true
				}
			}
			return false
		}
		prog, _ := invariants.BuildSSA(r.Types(), func(pkg *invariants.TypedPackage) bool {
			return pkg != nil && pkg.Types != nil && pkg.Info != nil && importsRefusal(pkg.Types)
		})
		for _, write := range Scan(prog, reject) {
			r.ReportAt(write.Pos, write.Func, "%s changes a refusal %s", write.Func, write.Origin)
		}
	},
}}}
