package forbiddencalls

import (
	"go/ast"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

const branchRemovalFile = "internal/workspace/branch_removal.go"

var workerBranches = []invariants.Invariant{{
	// Whoever deletes a worker's folder has a consent, and only the check for
	// work that nothing else holds gives one, for the branch that the caller
	// holds. A folder deleted any other way may hold the only copy of a
	// worker's files.
	Name: "worker-folders-are-deleted-with-consent",
	Anchors: []invariants.Anchor{
		invariants.File("lycaon/" + branchRemovalFile),
		invariants.Func("internal/workspace", "checkedRemoval"),
		invariants.Decl("internal/workspace", "RemovalConsent.hold"),
	},
	Exempt: []invariants.Exemption{
		{Key: branchRemovalFile + ":removeBranchRecord", Reason: "deletes what the engine recorded beside a folder, never the folder"},
		{Key: branchRemovalFile + ":removeRecordPart", Reason: "deletes one entry of that record"},
		{Key: branchRemovalFile + ":discardUnfinishedCopy", Reason: "deletes a copy that the same call began, which no worker was given"},
	},
	Check: func(r *invariants.Run) {
		deletions := []invariants.Identity{{Pkg: "os", Name: "RemoveAll"}, {Pkg: "os", Recv: "Root", Name: "RemoveAll"}}
		for _, f := range r.GoFiles(invariants.Production, "internal/workspace") {
			for _, decl := range f.Syntax().Decls {
				owner, consents := "", false
				if fn, ok := decl.(*ast.FuncDecl); ok {
					owner = invariants.FuncName(fn)
					consents = f.Rel == branchRemovalFile && invariants.ReceiverType(fn) == "RemovalConsent"
				}
				r.RefsTo(f, decl, func(ref invariants.Reference) {
					if !consents && !r.Exempt(f.Rel+":"+owner) {
						r.ReportAt(ref.Pos, "deletes a folder without a RemovalConsent; let the removal check judge it under a hold")
					}
				}, deletions...)
				if owner == "checkedRemoval" {
					continue
				}
				ast.Inspect(decl, func(n ast.Node) bool {
					if lit, ok := n.(*ast.CompositeLit); ok && invariants.TypeName(lit.Type) == "RemovalConsent" && len(lit.Elts) > 0 {
						r.ReportAt(lit.Pos(), "consents to a removal without its check; only checkedRemoval consents")
					}
					return true
				})
			}
		}
	},
}}
