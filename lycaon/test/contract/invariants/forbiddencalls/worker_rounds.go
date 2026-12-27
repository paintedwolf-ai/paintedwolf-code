package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var workerRoundEvidence = []invariants.Invariant{{
	Name:  "worker-round-change-evidence",
	Claim: "Only worker records interpret a round's raw checkpoint. A missing checkpoint does not rule out a pending result.",
	Anchors: []invariants.Anchor{
		invariants.Decl("internal/workerrecords", "Round.CheckpointID"),
		invariants.Func("internal/workerrecords", "Round.Changed"),
	},
	Check: checkWorkerRoundEvidence,
}}

func checkWorkerRoundEvidence(r *invariants.Run) {
	owner := r.Types().Packages[internalPath+"workerrecords"].Types
	round := owner.Scope().Lookup("Round")
	field, _, _ := types.LookupFieldOrMethod(round.Type(), false, owner, "CheckpointID")
	if field == nil {
		r.Fatalf("worker round has no checkpoint field")
	}
	for _, f := range r.GoFiles(invariants.Production, "internal") {
		if f.Pkg == owner.Path() {
			continue
		}
		pkg := r.Types().Packages[f.Pkg]
		if pkg == nil {
			continue
		}
		ast.Inspect(f.Syntax(), func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if ok && pkg.Info.Uses[id] == field {
				r.ReportAt(id.Pos(), f.Site(id.Pos()), "ask the round for its change evidence or publication")
			}
			return true
		})
	}
}
