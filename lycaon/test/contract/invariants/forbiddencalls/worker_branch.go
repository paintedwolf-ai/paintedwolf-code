package forbiddencalls

import (
	"go/ast"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var workerBranchOwnership = []invariants.Invariant{{
	Name:  "worker-folder-ownership",
	Claim: "Both worker folder sweeps read the same durable references. Only their owner releases them, and only branch inspection proves disposal.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/workspace", "ReconcileStaleSandboxes"),
		invariants.Func("internal/workspace", "ReconcileSandboxRoots"),
		invariants.Func("internal/workerrecords", "Store.ReferencedBranchNames"),
		invariants.Func("internal/workerrecords", "ReleaseBranchReference"),
		invariants.Func("internal/workspace", "InspectBranch"),
	},
	Exempt: []invariants.Exemption{
		{Key: "internal/workerrecords/branch_references.go:BranchReferences:ListReferencedWorkerBranches", Reason: "reads jobs and lane preparations in one snapshot"},
		{Key: "internal/workerrecords/branch_references.go:ReleaseBranchReference:ClearWorkerJobWorkspaceRoot", Reason: "checks remaining owners inside the release transaction"},
		{Key: "internal/workerrecords/branch_references.go:ReleaseBranchReference:ReleaseWorkerPreparationFolder", Reason: "checks remaining owners inside the release transaction"},
		{Key: "internal/workspace/branch_inspection.go:accountBranchFiles:VerifyDisposal", Reason: "checks every materialized file before release"},
		{Key: "internal/workspace/branch_inspection.go:InspectBranch:viewChanges", Reason: "selects the evidence for this use of the folder"},
		{Key: "internal/workspace/branch_inspection.go:InspectBranch:accountBranchFiles", Reason: "selects the evidence for this use of the folder"},
		{Key: "internal/worker/branch_disposal.go:releaseBranch:ReleaseBranchReference", Reason: "holds exclusive use from inspection through the final job release"},
		{Key: "internal/worker/branch_disposal.go:releaseRetiredPreparation:ReleaseBranchReference", Reason: "checks a retired preparation under exclusive use"},
		{Key: "internal/workspace/evict.go:EvictJobTree:removeEvictedTree", Reason: "verifies the saved files under exclusive use"},
		{Key: "internal/workspace/evict_checkpoint.go:EvictVerifiedCheckpointBranch:removeEvictedTree", Reason: "verifies the checkpoint before discarding its working material"},
		{Key: "internal/workspace/reconcile.go:reconcileStaleSandboxCandidate:removeJobSandboxTreeAndMeta", Reason: "rechecks references and settles the live project branch"},
		{Key: "internal/workspace/reconcile_roots.go:removeUnownedBranch:removeJobSandboxTreeAndMeta", Reason: "rechecks references and settles the detached project branch"},
	},
	Check: checkBranchOwnership,
}}

func checkBranchOwnership(r *invariants.Run) {
	const workspace = internalPath + "workspace"
	const records = internalPath + "workerrecords"
	const db = internalPath + "db"
	guarded := []invariants.Identity{
		{Pkg: db, Recv: "Queries", Name: "ListReferencedWorkerBranches"},
		{Pkg: db, Recv: "Queries", Name: "ClearWorkerJobWorkspaceRoot"},
		{Pkg: db, Recv: "Queries", Name: "ReleaseWorkerPreparationFolder"},
		{Pkg: internalPath + "workspacebaseline", Name: "VerifyDisposal"},
		{Pkg: workspace, Name: "viewChanges"},
		{Pkg: workspace, Name: "accountBranchFiles"},
		{Pkg: records, Name: "ReleaseBranchReference"},
		{Pkg: workspace, Name: "removeEvictedTree"},
		{Pkg: workspace, Name: "removeJobSandboxTreeAndMeta"},
	}
	reader := invariants.Identity{Pkg: records, Recv: "Store", Name: "ReferencedBranchNames"}
	sweeps := []invariants.Identity{
		{Pkg: workspace, Name: "ReconcileStaleSandboxes"},
		{Pkg: workspace, Name: "ReconcileSandboxRoots"},
	}
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for _, f := range pkg.Files {
			file := f.Syntax()
			r.RefsTo(f, file, func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, f.Site(ref.Pos)+":"+ref.Object.Name, "uses %s outside branch ownership", ref.Object)
			}, guarded...)
			r.RefsTo(f, file, func(ref invariants.Reference) {
				if !sweepReadsReferences(pkg.Info, file, ref, reader) {
					r.ReportAt(ref.Pos, f.Site(ref.Pos), "%s must receive Store.ReferencedBranchNames directly", ref.Object)
				}
			}, sweeps...)
		}
	}
}

// Check references as well as calls so detaching a sweep cannot hide its reader.
func sweepReadsReferences(info *types.Info, file *ast.File, ref invariants.Reference, reader invariants.Identity) bool {
	for call := range ast.Preorder(file) {
		c, ok := call.(*ast.CallExpr)
		if !ok || len(c.Args) == 0 || ref.Pos < c.Fun.Pos() || ref.Pos >= c.Fun.End() {
			continue
		}
		fn := calledFunc(info, c)
		if fn == nil {
			continue
		}
		if id, _, ok := invariants.IdentityOf(fn); !ok || id != ref.Object {
			continue
		}
		sel, ok := ast.Unparen(c.Args[len(c.Args)-1]).(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, _, ok := invariants.IdentityOf(info.Uses[sel.Sel])
		return ok && id == reader
	}
	return false
}
