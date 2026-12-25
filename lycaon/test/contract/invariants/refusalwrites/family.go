// Package refusalwrites holds the contract that a refusal is changed only by
// the function that made it or as a copy.
package refusalwrites

import (
	"go/types"
	"runtime/debug"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const refusalPackage = "internal/toolrejection"

// Family is the rule table for writes into refusals.
var Family = invariants.Family{Name: "refusalwrites", Invariants: []invariants.Invariant{{
	Name:    "refusals-are-changed-only-as-copies",
	Claim:   "A function writes facts only into a refusal it made or cloned, because whoever raised or keeps the other one still reads it.",
	Anchors: []invariants.Anchor{invariants.Decl(refusalPackage, "ToolReject"), invariants.Func(refusalPackage, "Amend")},
	Check: func(r *invariants.Run) {
		reject := r.TypedPackage(refusalPackage).Types.Scope().Lookup("ToolReject").Type().(*types.Named)
		prog, _ := invariants.BuildSSA(r.Types(), func(pkg *invariants.TypedPackage) bool {
			return pkg != nil && pkg.Types != nil && pkg.Info != nil
		})
		writes := Scan(prog, reject)
		prog = nil
		debug.FreeOSMemory()
		for _, write := range writes {
			r.ReportAt(write.Pos, write.Func, "%s changes a refusal %s", write.Func, write.Origin)
		}
	},
}}}
