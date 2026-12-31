package forbiddencalls

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var workerBranchReferences = []invariants.Invariant{{
	Name:  "worker-folder-references",
	Claim: "Both worker folder sweeps read the same durable references. Only branch disposal releases them after the last holder settles, and only branch inspection proves disposal. Only rebuilding a view writes its checkpoint entries. JobMeta classifies folder readiness and settlement. Only a retained child claim supplies inherited files and Git state.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/workspace", "ReconcileStaleSandboxes"),
		invariants.Func("internal/workspace", "ReconcileSandboxRoots"),
		invariants.Func("internal/workerrecords", "Store.ReferencedBranchNames"),
		invariants.Func("internal/workerrecords", "ReleaseBranchReference"),
		invariants.Func("internal/workspace", "InspectBranch"),
		invariants.Func("internal/workspace", "JobMeta.folderState"),
		invariants.Func("internal/layeredfs/recovery", "Coordinator.WorkerParents"),
		invariants.Func("internal/workspace", "Manager.DestroyWorkerWorkspace"),
		invariants.Func("internal/layeredfs/recovery", "Coordinator.ApplyCheckpointToView"),
	},
	Exempt: []invariants.Exemption{
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:(*Binding).withdrawReplacement:removeEmptySkeleton", Reason: "withdraws only the empty replacement when the old record remains"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:withdrawEmptyRecord:Remove", Reason: "only the original empty folder held across a failed first write"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:removeEmptySkeleton:withdrawEmptyRecord", Reason: "keeps a committed record with the tree it identifies"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/sandbox_layout.go:(*Manager).prepareReserved:withdrawEmptyRecord", Reason: "withdraws an empty mirror after a failed first write"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/overlay_copy.go:(*Manager).DestroyWorkerWorkspace:removeHeldLocks", Reason: "withdraws both locks after release of the last binding"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/placement.go:forgetPlacedBranch:removeHeldLocks", Reason: "withdraws logical locks only after the checked mirror is gone"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/reconcile.go:sweepFolder:removeHeldLocks", Reason: "both sweeps withdraw the locks only after the worker and its record are gone"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/unfinished.go:(*Manager).DiscardUnboundBranch:removeHeldLocks", Reason: "retires a confirmed unbound preparation"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:removeVerifiedTree:stageWorkerRemoval", Reason: "stages the verified identity under the device lock"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:removeEmptySkeleton:Remove", Reason: "takes back an empty directory before a record exists"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:finishTreeRemoval:Remove", Reason: "clears the staged manifest"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/reconcile_roots.go:reconcileDetachedBranchBucket:Remove", Reason: "removes only an empty detached bucket"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_folder.go:removeBranchLock:Remove", Reason: "removes a checked lock name from the held project"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/unfinished.go:(*Manager).rollbackPreparation:removeBranchMetadata", Reason: "withdraws a failed preparation through metadata release"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_create.go:(*provisionLock).removeCreated:removeBranchLock", Reason: "withdraws the lock created by this attempt"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_use.go:(*exclusiveBranch).removeHeldLocks:removeBranchLock", Reason: "clears the two lock names after release"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_release.go:removeReleasedTree:removeEmptySkeleton", Reason: "takes back an empty branch without a record"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:removeVerifiedTree:removeEmptySkeleton", Reason: "checks an unstaged branch without metadata"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_create.go:(*Manager).createBranchSkeleton:removeEmptySkeleton", Reason: "withdraws an empty branch before its first record"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_inspection.go:accountBranchFiles:permitsCopyRemoval", Reason: "checks before releasing references"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_release.go:removeReleasedTree:permitsCopyRemoval", Reason: "checks before using a saved receipt"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_git.go:cleanupFailedPrepare:RemoveAllForceWritable", Reason: "withdraws a failed preparation"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/eagercopy_release.go:(*eagerViewState).settleRelease:RemoveAllForceWritable", Reason: "clears private runtime files only"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/adapter/tree_writer.go:(*TreeWriter).remove:RemoveAllForceWritable", Reason: "replaces one entry inside the copied tree that is being rebuilt"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/overlay_copy.go:(*JobMeta).markSnapshotCompleteWithClaim:ParentCheckpointIDs", Reason: "records the preparation that created this folder"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/job_meta.go:hasLayeredV2Fields:ParentCheckpointIDs", Reason: "identifies the record format"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/stacked_parent.go:JobMeta.checkedParents:ParentCheckpointIDs", Reason: "checks the record against the retained preparation"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/stacked_parent.go:JobMeta.surveyParents:ParentCheckpointIDs", Reason: "locates the store for read-only inspection and checks its claim"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/round_start.go:BranchStartsFrom:ParentCheckpointIDs", Reason: "names a settled round's base for its lineage and opens no files; a preparation from that base takes and verifies its own claim"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/stacked.go:(*Coordinator).stackedParents:OpenCheckpointChainLayers", Reason: "opens the preparation in its original order"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/stacked_promote.go:resolveStackedPromotionPlan:OpenCheckpointChainLayers", Reason: "plans promotion from the selected publication"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/stacked_parent.go:(*Manager).PublishSealedOverlayCheckpoint:OpenCheckpointChainLayers", Reason: "publishes a named overlay and its explicit base"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_storage.go:releaseFolder:removeReleasedTree", Reason: "checks the physical folder after settlement"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_storage.go:releaseFolder:removeBranchMetadata", Reason: "removes the record after both moves"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_storage.go:releaseFolder:releaseBranchRetention", Reason: "keeps the journal through storage verification"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_storage.go:branchStorage.checkStorage:ProveWorkerRelease", Reason: "checks the journal and branch address together"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/reconcile.go:sweepFolder:releaseFolder", Reason: "passes the second reference check through settlement"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/overlay_copy.go:(*Manager).releaseWorkerFiles:releaseFolder", Reason: "uses the same release as the sweeps"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:removeVerifiedTree:finishTreeRemoval", Reason: "stages the tree before storage"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:(*Manager).rebuildWorkerWorkspace:ParentCheckpointIDs", Reason: "carries the checked parent chain through interrupted preparation"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:(*Manager).rebuildWorkerWorkspace:removeVerifiedTree", Reason: "finishes prior eviction before reusing the address"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:(*Manager).rebuildWorkerWorkspace:evictCheckpointStorage", Reason: "completes interrupted retirement under the provision lock"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:stageWorkerRemoval:MoveToRemoving", Reason: "moves working storage before clearing either location"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:stageWorkerRemoval:RenameGuarded", Reason: "moves a verified tree by identity"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/retire_storage.go:(*WorkingProof).MoveToRemoving:RenameGuarded", Reason: "moves only the proven storage"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/retire_storage.go:(*WorkingProof).retireBacking:MoveToRemoving", Reason: "resumes retirement through the same identity check"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/retire_storage.go:(*WorkingProof).retireBacking:clearDirEntries", Reason: "clears only staged storage"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/runtime_recovery.go:(*Coordinator).ReleaseWorkerResult:retireBacking", Reason: "releases the backing before the journal"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/retention_gc.go:(*Coordinator).EvictDisposableWorkingMaterial:retireBacking", Reason: "evicts storage after the tree moves"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:stageWorkerRemoval:Evicted", Reason: "records eviction while staging the verified tree"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict_checkpoint.go:(*Manager).RebuildWorkerWorkspaceFromCheckpoint:RecoverWorkerView", Reason: "rebuilds the leased branch"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/recover.go:(*Coordinator).RecoverWorkerView:recoverWorkerView", Reason: "runs the journal and identity checks"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/recover.go:recoverWorkerView:reconstructViewFromManifest", Reason: "uses the verified checkpoint"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/recover_helpers.go:reconstructViewFromManifest:ApplyCheckpointToView", Reason: "fills the newly prepared view"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/reconstruct.go:(*Coordinator).ApplyCheckpointToView:applyCheckpointToView", Reason: "reconstructs the checkpoint"},
		{Call: "check", Finding: "violation", Key: "internal/layeredfs/recovery/reconstruct.go:applyCheckpointToView:applySingleEntryToView", Reason: "writes entries in reconstruction order"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_release.go:removeReleasedTree:removeVerifiedTree", Reason: "matches the release proof or verifies the remaining files"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_create.go:(*Manager).createBranchSkeleton:removeReleasedTree", Reason: "checks a previous folder before replacing it"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:(*Binding).discardFailedCopy:removeReleasedTree", Reason: "checks a failed rebuild before cleanup"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_create.go:(*Manager).createBranchSkeleton:removeBranchMetadata", Reason: "replaces the record after checking the previous folder"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/overlay_copy.go:(*Manager).releaseBranchRetention:ReleaseWorkerResult", Reason: "releases the journal through its coordinator"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict_checkpoint.go:(*Manager).EvictWorkerBranch:EvictJobTree", Reason: "verifies the saved baseline and overlay"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict_checkpoint.go:(*Manager).EvictWorkerBranch:evictCheckpointStorage", Reason: "uses the verified journal checkpoint"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict_checkpoint.go:branchStorage.evictCheckpointStorage:EvictDisposableWorkingMaterial", Reason: "releases working storage under checkpoint inspection"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/placement.go:forgetPlacedBranch:ForgetBranch", Reason: "ends the placement after releasing the physical branch"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_removal.go:finishTreeRemoval:RemoveAllForceWritable", Reason: "removes only the verified folder"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/placement.go:removeLayoutMirror:removeBranchMetadata", Reason: "releases the registered layout only"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/metadata_release.go:removeBranchMetadata:RemoveAll", Reason: "removes only known working directories under the held root"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/metadata_release.go:removeBranchMetadata:Remove", Reason: "removes files before the worker record"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/materialized_branch.go:(*Manager).reopenMaterializedBranch:RemoveAll", Reason: "replaces the backing of a materialized view"},
		{Call: "check", Finding: "violation", Key: "internal/worker/sql_workspace.go:(*SQLStore).SetWorkerWorkspace:BindWorkerRoundStart", Reason: "records what the bound folder already contained"},
		{Call: "check", Finding: "violation", Key: "internal/worker/sql_workspace.go:(*SQLStore).SetWorkerWorkspace:SetWorkerJobWorkspace", Reason: "binds the job in the same transaction as the round start"},
		{Call: "check", Finding: "violation", Key: "internal/workerrecords/branch_references.go:BranchReferences:ListReferencedWorkerBranches", Reason: "reads jobs and lane preparations in one snapshot"},
		{Call: "check", Finding: "violation", Key: "internal/workerrecords/branch_references.go:ReleaseBranchReference:ClearWorkerJobWorkspaceRoot", Reason: "checks remaining holders inside the release transaction"},
		{Call: "check", Finding: "violation", Key: "internal/workerrecords/branch_references.go:ReleaseBranchReference:ReleaseWorkerPreparationFolder", Reason: "checks remaining holders inside the release transaction"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_inspection.go:accountBranchFiles:VerifyDisposal", Reason: "checks every materialized file before release"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_inspection.go:InspectBranch:viewChanges", Reason: "selects the evidence for this use of the folder"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_inspection.go:InspectBranch:accountBranchFiles", Reason: "selects the evidence for this use of the folder"},
		{Call: "check", Finding: "violation", Key: "internal/worker/branch_disposal.go:branchDisposal.releaseFolder:releaseVerifiedBranch", Reason: "settles the last holder through workspace destruction under exclusive use"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/branch_storage.go:(*Manager).PrepareFolderRelease:settleBranchRuntime", Reason: "closes the recorded runtime before the release transaction"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/reconcile_views.go:(*Manager).SettleBranchRuntime:settleBranchRuntime", Reason: "uses the same settlement for cancellation and sweeps"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/reconcile_views.go:(*Manager).settleBranchRuntime:releaseBranchRuntime", Reason: "settles the live adapter under the recorded view"},
		{Call: "check", Finding: "violation", Key: "internal/worker/branch_disposal.go:branchDisposal.releaseVerifiedBranch:ReleaseBranchReference", Reason: "withdraws only the checked reference and verifies the remaining holders in one transaction"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/evict.go:evictTree:removeVerifiedTree", Reason: "verifies the saved files under exclusive use"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/reconcile.go:reconcileStaleSandboxCandidate:sweepFolder", Reason: "rechecks references and settles the live project branch"},
		{Call: "check", Finding: "violation", Key: "internal/workspace/reconcile_roots.go:removeUnownedBranch:sweepFolder", Reason: "rechecks references and settles the detached project branch"},
	},
	Check: checkBranchReferences,
}, {
	Name:  "worker-settled-change-proof",
	Claim: "Round settlement uses the logical checkpoint changes. Only inventory, journal snapshots and the flushes of mounts and working copies inspect physical names. Only a worker paused for a decision can use live entries and a live source revision to build the parent proof.",
	Anchors: []invariants.Anchor{
		invariants.Func("internal/workspace", "InspectBranch"),
		invariants.Func("internal/worker", "BranchService.inspectRound"),
		invariants.Func("internal/session/workeroutcomes", "Summaries.LiveProof"),
		invariants.Func("internal/session/workeroutcomes", "Summaries.committedProof"),
	},
	Check: checkWorkerChangeProof,
}}

func ownedFolderField(obj types.Object) bool {
	field, ok := obj.(*types.Var)
	if !ok || !field.IsField() || field.Pkg() == nil || field.Pkg().Path() != internalPath+"workspace" {
		return false
	}
	var typeName string
	switch field.Name() {
	case "SnapshotComplete", "Settled", "ParentCheckpointIDs":
		typeName = "JobMeta"
	case "Evicted":
		typeName = "folderRelease"
	default:
		return false
	}
	decl := field.Pkg().Scope().Lookup(typeName)
	if decl == nil {
		return false
	}
	want, _, _ := types.LookupFieldOrMethod(decl.Type(), false, field.Pkg(), field.Name())
	return want == field
}

func checkBranchReferences(r *invariants.Run) {
	const workspace = internalPath + "workspace"
	const records = internalPath + "workerrecords"
	const db = internalPath + "db"
	const recovery = internalPath + "layeredfs/recovery"
	guarded := []invariants.Identity{
		{Pkg: recovery, Recv: "Coordinator", Name: "RecoverWorkerView"},
		{Pkg: recovery, Name: "recoverWorkerView"},
		{Pkg: recovery, Name: "reconstructViewFromManifest"},
		{Pkg: recovery, Recv: "Coordinator", Name: "ApplyCheckpointToView"},
		{Pkg: recovery, Name: "applyCheckpointToView"},
		{Pkg: recovery, Name: "applySingleEntryToView"},
		{Pkg: db, Recv: "Queries", Name: "BindWorkerRoundStart"},
		{Pkg: db, Recv: "Queries", Name: "SetWorkerJobWorkspace"},
		{Pkg: db, Recv: "Queries", Name: "ListReferencedWorkerBranches"},
		{Pkg: db, Recv: "Queries", Name: "ClearWorkerJobWorkspaceRoot"},
		{Pkg: db, Recv: "Queries", Name: "ReleaseWorkerPreparationFolder"},
		{Pkg: internalPath + "workspacebaseline", Name: "VerifyDisposal"},
		{Pkg: workspace, Name: "viewChanges"},
		{Pkg: workspace, Name: "accountBranchFiles"},
		{Pkg: workspace, Recv: "JobMeta", Name: "permitsCopyRemoval"},
		{Pkg: internalPath + "layeredfs/adapter", Name: "RemoveAllForceWritable"},
		{Pkg: records, Name: "ReleaseBranchReference"},
		{Pkg: internalPath + "worker", Recv: "branchDisposal", Name: "releaseVerifiedBranch"},
		{Pkg: workspace, Recv: "Manager", Name: "settleBranchRuntime"},
		{Pkg: workspace, Recv: "Manager", Name: "releaseBranchRuntime"},
		{Pkg: workspace, Name: "stageWorkerRemoval"},
		{Pkg: workspace, Name: "removeBranchLock"},
		{Pkg: workspace, Recv: "exclusiveBranch", Name: "removeHeldLocks"},
		{Pkg: workspace, Name: "removeEmptySkeleton"},
		{Pkg: workspace, Name: "withdrawEmptyRecord"},
		{Pkg: workspace, Name: "removeReleasedTree"},
		{Pkg: workspace, Name: "removeVerifiedTree"},
		{Pkg: workspace, Name: "removeBranchMetadata"},
		{Pkg: workspace, Recv: "Manager", Name: "releaseBranchRetention"},
		{Pkg: workspace, Recv: "branchStorage", Name: "evictCheckpointStorage"},
		{Pkg: workspace, Name: "EvictJobTree"},
		{Pkg: recovery, Recv: "Coordinator", Name: "ReleaseWorkerResult"},
		{Pkg: recovery, Recv: "Coordinator", Name: "EvictDisposableWorkingMaterial"},
		{Pkg: internalPath + "workerplacement", Name: "ForgetBranch"},
		{Pkg: workspace, Name: "sweepFolder"},
		{Pkg: workspace, Name: "releaseFolder"},
		{Pkg: workspace, Name: "finishTreeRemoval"},
		{Pkg: recovery, Recv: "Coordinator", Name: "ProveWorkerRelease"},
		{Pkg: recovery, Recv: "Coordinator", Name: "OpenCheckpointChainLayers"},
		{Pkg: recovery, Recv: "WorkingProof", Name: "MoveToRemoving"},
		{Pkg: recovery, Recv: "WorkingProof", Name: "retireBacking"},
		{Pkg: recovery, Name: "clearDirEntries"},
	}
	reader := invariants.Identity{Pkg: records, Recv: "Store", Name: "ReferencedBranchNames"}
	sweeps := []invariants.Identity{
		{Pkg: workspace, Name: "ReconcileStaleSandboxes"},
		{Pkg: workspace, Name: "ReconcileSandboxRoots"},
	}
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		doors := guarded
		if pkg.Path == workspace || pkg.Path == recovery {
			doors = append(doors, invariants.Identity{Pkg: internalPath + "fseffect", Name: "RenameGuarded"})
		}
		if pkg.Path == workspace {
			doors = append(doors,
				invariants.Identity{Pkg: "os", Name: "RemoveAll"},
				invariants.Identity{Pkg: "os", Recv: "Root", Name: "RemoveAll"},
				invariants.Identity{Pkg: "os", Recv: "Root", Name: "Remove"},
			)
		}
		for _, f := range pkg.Files {
			file := f.Syntax()
			if f.Rel != "internal/workspace/folder_state.go" {
				ast.Inspect(file, func(n ast.Node) bool {
					sel, ok := n.(*ast.SelectorExpr)
					if ok && ownedFolderField(pkg.Info.Uses[sel.Sel]) {
						r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(sel.Pos()) + ":" + sel.Sel.Name}, "read folder readiness through JobMeta.folderState and parents through the retained claim")
					}
					return true
				})
			}
			r.RefsTo(f, file, func(ref invariants.Reference) {
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos) + ":" + ref.Object.Name}, "uses %s outside branch reference control", ref.Object)
			}, doors...)
			r.RefsTo(f, file, func(ref invariants.Reference) {
				if !sweepReadsReferences(pkg.Info, file, ref, reader) {
					r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos)}, "%s must receive Store.ReferencedBranchNames directly", ref.Object)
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

// A method value can hide the selection just as a runtime flag can.
func logicalEnumeration(info *types.Info, file *ast.File, ref invariants.Reference) bool {
	for node := range ast.Preorder(file) {
		c, ok := node.(*ast.CallExpr)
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
		v := info.Types[c.Args[len(c.Args)-1]].Value
		return v != nil && v.Kind() == constant.Bool && constant.BoolVal(v)
	}
	return false
}

func checkWorkerChangeProof(r *invariants.Run) {
	const layer = internalPath + "layeredfs"
	const consumer = layer + "/consumer"
	enumerate := invariants.Identity{Pkg: layer, Recv: "Core", Name: "EnumerateChanges"}
	inventory := invariants.Identity{Pkg: consumer, Recv: "Engine", Name: "collectChangeDelta"}
	const worker = internalPath + "worker"
	const outcomes = internalPath + "session/workeroutcomes"
	inspect := invariants.Identity{Pkg: internalPath + "workspace", Name: "InspectBranch"}
	round := invariants.Identity{Pkg: worker, Recv: "BranchService", Name: "inspectRound"}
	live := invariants.Identity{Pkg: outcomes, Recv: "Summaries", Name: "LiveProof"}
	for _, pkg := range r.TypedPackages(invariants.Source...) {
		for _, f := range pkg.Files {
			r.RefsTo(f, f.Syntax(), func(ref invariants.Reference) {
				var caller invariants.Identity
				if fn := f.EnclosingFunc(ref.Pos); fn != nil {
					caller, _, _ = invariants.IdentityOf(pkg.Info.Defs[fn.Name])
				}
				if ref.Object != enumerate && ref.Object != inventory && pkg.Path != worker && pkg.Path != outcomes {
					return
				}
				switch ref.Object {
				case enumerate:
					switch caller {
					case inventory,
						(invariants.Identity{Pkg: layer, Name: "snapshotJournal"}),
						(invariants.Identity{Pkg: layer + "/adapter", Recv: "statCapture", Name: "reconcileCoreEntries"}),
						(invariants.Identity{Pkg: layer + "/adapter/fuselinux", Name: "collectBoundedFlushPaths"}),
						(invariants.Identity{Pkg: layer + "/adapter/nfsdarwin", Recv: "Adapter", Name: "syncMountedRootFiles"}):
						return
					}
					if !logicalEnumeration(pkg.Info, f.Syntax(), ref) {
						r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos) + ":" + ref.Object.Name}, "use the logical checkpoint list for worker changes")
					}
					return
				case inventory:
					if caller.Pkg != consumer || caller.Recv != "Engine" || (caller.Name != "BuildOrientationInventory" && caller.Name != "SurveyBranch" && caller.Name != "SearchWorkspace") {
						r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos) + ":" + ref.Object.Name}, "only inventory and search need hidden names")
					}
					return

				case inspect:
					if caller == round || caller == (invariants.Identity{Pkg: worker, Name: "verifyDisposedTree"}) ||
						caller == (invariants.Identity{Pkg: worker, Recv: "branchDisposal", Name: "releaseFolder"}) {
						return
					}
				case round:
					if caller.Recv == "BranchService" && caller.Pkg == worker && (caller.Name == "prepareCompletion" || caller.Name == "keepChanges") {
						return
					}
				case live:
					if caller == (invariants.Identity{Pkg: outcomes, Recv: "Summaries", Name: "Append"}) && insideWorkerDecision(pkg.Info, f.Syntax(), ref.Pos) {
						return
					}
				default:
					if caller == live {
						return
					}
				}
				r.ReportAt(ref.Pos, invariants.ID{Call: "check", Finding: "violation", Key: f.Site(ref.Pos) + ":" + ref.Object.Name}, "read the committed worker report instead of %s", ref.Object)
			}, enumerate, inventory, inspect, round, live, invariants.Identity{Pkg: outcomes, Recv: "SummaryVerification", Name: "Revision"})
			if pkg.Path != outcomes {
				continue
			}
			for node := range ast.Preorder(f.Syntax()) {
				sel, ok := node.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "inspectEntries" {
					continue
				}
				obj := pkg.Info.Uses[sel.Sel]
				if obj == nil || obj.Pkg() == nil || obj.Pkg().Scope().Lookup("Summaries") == nil {
					continue
				}
				field, _, _ := types.LookupFieldOrMethod(obj.Pkg().Scope().Lookup("Summaries").Type(), false, obj.Pkg(), "inspectEntries")
				if field != obj {
					continue
				}
				if fn := f.EnclosingFunc(sel.Pos()); fn != nil {
					if id, _, ok := invariants.IdentityOf(pkg.Info.Defs[fn.Name]); ok && id == live {
						continue
					}
				}
				r.ReportAt(sel.Pos(), invariants.ID{Call: "check", Finding: "violation", Key: f.Site(sel.Pos()) + ":inspectEntries"}, "only a decision request can survey an unfinished worker")
			}
		}
	}
}

func insideWorkerDecision(info *types.Info, file *ast.File, pos token.Pos) bool {
	for node := range ast.Preorder(file) {
		branch, ok := node.(*ast.IfStmt)
		if !ok || pos < branch.Body.Pos() || pos >= branch.Body.End() {
			continue
		}
		eq, ok := ast.Unparen(branch.Cond).(*ast.BinaryExpr)
		if !ok || eq.Op != token.EQL {
			continue
		}
		for part := range ast.Preorder(eq) {
			if ident, ok := part.(*ast.Ident); ok {
				id, _, found := invariants.IdentityOf(info.Uses[ident])
				if found && id == (invariants.Identity{Pkg: "github.com/lycaon/lycaon/pkg/api", Name: "WorkerSummaryStatusNeedsDecision"}) {
					return true
				}
			}
		}
	}
	return false
}
