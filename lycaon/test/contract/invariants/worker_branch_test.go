package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerFolderReferences(t *testing.T) {
	t.Parallel()
	const caller = "internal/worker/sweep.go"
	const allowed = `package worker
import (
	"github.com/lycaon/lycaon/internal/db"
	w "github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workerrecords"
)
func run(s *workerrecords.Store, q *db.Queries) {
	w.ReconcileSandboxRoots(s.ReferencedBranchNames)
	w.ReconcileStaleSandboxes(s.ReferencedBranchNames)
	workerrecords.BranchReferences(q)
	w.InspectBranch()
}
`
	files := map[string]string{
		"lycaon/internal/fseffect/move.go":                       "package fseffect\nfunc RenameGuarded() {}",
		"lycaon/internal/layeredfs/recovery/runtime_recovery.go": "package recovery\nfunc (*Coordinator) ReleaseWorkerResult() { new(WorkingProof).retireBacking() }",
		"lycaon/internal/layeredfs/recovery/retention_gc.go":     "package recovery\nfunc (*Coordinator) EvictDisposableWorkingMaterial() { new(WorkingProof).retireBacking() }",
		"lycaon/internal/layeredfs/recovery/retire_storage.go": `package recovery
import "github.com/lycaon/lycaon/internal/fseffect"
func (*WorkingProof) MoveToRemoving() { fseffect.RenameGuarded() }
func (p *WorkingProof) retireBacking() { p.MoveToRemoving(); clearDirEntries() }`,
		"lycaon/internal/layeredfs/recovery/recover.go": `package recovery
type Coordinator struct{}
func (*Coordinator) ProveWorkerRelease() {}
func (*Coordinator) WorkerParents() {}
func (*Coordinator) OpenCheckpointChainLayers() {}
type WorkingProof struct{}
func clearDirEntries() {}
func (c *Coordinator) RecoverWorkerView() { recoverWorkerView(c) }
func recoverWorkerView(c *Coordinator) { reconstructViewFromManifest(c) }`,
		"lycaon/internal/layeredfs/recovery/recover_helpers.go": `package recovery
func reconstructViewFromManifest(c *Coordinator) { c.ApplyCheckpointToView() }`,
		"lycaon/internal/layeredfs/recovery/reconstruct.go": `package recovery
func (*Coordinator) ApplyCheckpointToView() { applyCheckpointToView() }
func applyCheckpointToView() { applySingleEntryToView() }
func applySingleEntryToView() {}`,
		"lycaon/internal/workerplacement/folder.go": "package workerplacement\nfunc ForgetBranch() {}",

		"lycaon/" + caller: allowed,

		"lycaon/internal/db/query.go": `package db
type Queries struct{}
func (*Queries) BindWorkerRoundStart() {}
func (*Queries) SetWorkerJobWorkspace() {}
func (*Queries) ListReferencedWorkerBranches() {}
func (*Queries) ClearWorkerJobWorkspaceRoot() {}
func (*Queries) ReleaseWorkerPreparationFolder() {}
`,
		"lycaon/internal/workerrecords/branch_references.go": `package workerrecords
import "github.com/lycaon/lycaon/internal/db"
type Store struct{}
func (*Store) ReferencedBranchNames() {}
func BranchReferences(q *db.Queries) { q.ListReferencedWorkerBranches() }
func ReleaseBranchReference(q *db.Queries) {
	q.ClearWorkerJobWorkspaceRoot()
	q.ReleaseWorkerPreparationFolder()
}
`,
		"lycaon/internal/layeredfs/adapter/eagercopy_git.go": `package adapter
func RemoveAllForceWritable(string) error { return nil }
func cleanupFailedPrepare() { _ = RemoveAllForceWritable("failed") }`,
		"lycaon/internal/layeredfs/adapter/eagercopy_release.go": `package adapter
type eagerViewState struct{}
func (*eagerViewState) settleRelease() { _ = RemoveAllForceWritable("runtime") }`,
		"lycaon/internal/layeredfs/adapter/tree_writer.go": `package adapter
type TreeWriter struct{}
func (*TreeWriter) remove() error { return RemoveAllForceWritable("entry") }`,
		"lycaon/internal/workspacebaseline/proof.go": "package workspacebaseline\nfunc VerifyDisposal() {}",
		"lycaon/internal/workspace/branch_inspection.go": `package workspace
import "github.com/lycaon/lycaon/internal/workspacebaseline"
func ReconcileStaleSandboxes(read func()) { read() }
func ReconcileSandboxRoots(read func()) { read() }
func InspectBranch() { viewChanges(); accountBranchFiles() }
func viewChanges() {}
func accountBranchFiles() { JobMeta{}.permitsCopyRemoval(); workspacebaseline.VerifyDisposal() }
`,
		"lycaon/internal/workspace/evict_checkpoint.go": `package workspace
import "github.com/lycaon/lycaon/internal/layeredfs/recovery"
func (m *Manager) EvictWorkerBranch() { EvictJobTree(); branchStorage{}.evictCheckpointStorage() }
func EvictJobTree() {}
type branchStorage struct{}
func (branchStorage) evictCheckpointStorage() { evictTree(); new(recovery.Coordinator).EvictDisposableWorkingMaterial() }
func (*Manager) RebuildWorkerWorkspaceFromCheckpoint(c *recovery.Coordinator) { c.RecoverWorkerView() }`,
		"lycaon/internal/workspace/reconcile_roots.go": "package workspace\nimport \"os\"\nfunc removeUnownedBranch() { sweepFolder() }\nfunc reconcileDetachedBranchBucket(r *os.Root) { _ = r.Remove(\"bucket\") }",
		"lycaon/internal/worker/sql_workspace.go": `package worker
import "github.com/lycaon/lycaon/internal/db"
func (*SQLStore) SetWorkerWorkspace(q *db.Queries) { q.BindWorkerRoundStart(); q.SetWorkerJobWorkspace() }
`,
		"lycaon/internal/worker/branch_disposal.go": `package worker
import (
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workerrecords"
)
type (SQLStore struct{}; branchDisposal struct{})
func (d branchDisposal) releaseFolder(q *db.Queries) { d.releaseVerifiedBranch(q) }
func (d branchDisposal) releaseVerifiedBranch(q *db.Queries) { workerrecords.ReleaseBranchReference(q) }
`,
	}
	for name, body := range map[string]string{
		"folder_state": `type JobMeta struct{ SnapshotComplete, Settled bool; ParentCheckpointIDs []string }
type folderRelease struct{ Evicted bool }
func (m JobMeta) folderState() bool { return m.SnapshotComplete || m.Settled }`,
		"job_meta": "func hasLayeredV2Fields(m JobMeta) bool { return len(m.ParentCheckpointIDs) > 0 }",
		"stacked_parent": `import "github.com/lycaon/lycaon/internal/layeredfs/recovery"
func (m JobMeta) checkedParents() { _ = m.ParentCheckpointIDs }
func (m JobMeta) surveyParents() { _ = m.ParentCheckpointIDs }
func (*Manager) PublishSealedOverlayCheckpoint() { new(recovery.Coordinator).OpenCheckpointChainLayers() }`,
		"metadata_release": `import "os"
func removeBranchMetadata() { var r *os.Root; _ = r.RemoveAll("backing"); _ = r.Remove("state") }`,
		"branch_release": `func (JobMeta) permitsCopyRemoval() {}
func removeReleasedTree() { JobMeta{}.permitsCopyRemoval(); removeVerifiedTree(); removeEmptySkeleton() }`,
		"branch_folder": `import "os"
func removeBranchLock() { var r *os.Root; _ = r.Remove("lock") }`,
		"branch_use": `type exclusiveBranch struct{}
func (*exclusiveBranch) removeHeldLocks() { removeBranchLock() }`,
		"unfinished": "func (*Manager) rollbackPreparation() { removeBranchMetadata() }\nfunc (*Manager) DiscardUnboundBranch() { new(exclusiveBranch).removeHeldLocks() }",
		"branch_removal": `import (
	"os"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)
func removeVerifiedTree() { removeEmptySkeleton(); stageWorkerRemoval(); finishTreeRemoval() }
func withdrawEmptyRecord() { var r *os.Root; _ = r.Remove("meta") }
func removeEmptySkeleton() { withdrawEmptyRecord(); var r *os.Root; _ = r.Remove("empty") }
func stageWorkerRemoval() { fseffect.RenameGuarded(); new(recovery.WorkingProof).MoveToRemoving(); new(folderRelease).Evicted = true }
func finishTreeRemoval() { var r *os.Root; _ = r.Remove("stats"); _ = adapter.RemoveAllForceWritable("tree") }`,
		"branch_storage": `import "github.com/lycaon/lycaon/internal/layeredfs/recovery"
func (m *Manager) PrepareFolderRelease() { m.settleBranchRuntime() }
func (branchStorage) checkStorage() { new(recovery.Coordinator).ProveWorkerRelease() }
func releaseFolder() { removeReleasedTree(); new(Manager).releaseBranchRetention(); removeBranchMetadata() }`,
		"evict": `type Binding struct{}
func evictTree() { removeVerifiedTree() }
func (m *Manager) rebuildWorkerWorkspace(next *JobMeta) { next.ParentCheckpointIDs = nil; branchStorage{}.evictCheckpointStorage(); removeVerifiedTree() }
func (*Binding) withdrawReplacement() { removeEmptySkeleton() }
func (*Binding) discardFailedCopy() { removeReleasedTree() }`,
		"reconcile": `func reconcileStaleSandboxCandidate() { sweepFolder() }
func sweepFolder() { releaseFolder(); new(exclusiveBranch).removeHeldLocks() }`,
		"sandbox_layout": "func (*Manager) prepareReserved() { withdrawEmptyRecord() }",
		"branch_create":  "type provisionLock struct{}\nfunc (*provisionLock) removeCreated() { removeBranchLock() }\nfunc (*Manager) createBranchSkeleton() { removeEmptySkeleton(); removeReleasedTree(); removeBranchMetadata() }",
		"overlay_copy": `import "github.com/lycaon/lycaon/internal/layeredfs/recovery"
type Manager struct{}
func (m *JobMeta) markSnapshotCompleteWithClaim() { m.ParentCheckpointIDs = nil }
func (m *Manager) releaseBranchRetention() { new(recovery.Coordinator).ReleaseWorkerResult() }
func (m *Manager) DestroyWorkerWorkspace() { new(exclusiveBranch).removeHeldLocks(); m.releaseWorkerFiles() }
func (m *Manager) releaseWorkerFiles() { releaseFolder() }
func (m *Manager) releaseBranchRuntime() {}`,
		"reconcile_views": `func (m *Manager) SettleBranchRuntime() { m.settleBranchRuntime() }
func (m *Manager) settleBranchRuntime() { m.releaseBranchRuntime() }`,
		"placement": `import "github.com/lycaon/lycaon/internal/workerplacement"
func forgetPlacedBranch() { new(exclusiveBranch).removeHeldLocks(); workerplacement.ForgetBranch() }
func removeLayoutMirror() { removeBranchMetadata() }`,
		"round_start": "func BranchStartsFrom(m JobMeta) []string { return m.ParentCheckpointIDs }",
		"materialized_branch": `import "os"
func (*Manager) reopenMaterializedBranch() { _ = os.RemoveAll("backing") }`,
	} {
		files["lycaon/internal/workspace/"+name+".go"] = "package workspace\n" + body
	}
	files["lycaon/internal/layeredfs/recovery/stacked.go"] = "package recovery\nfunc (c *Coordinator) stackedParents() { c.OpenCheckpointChainLayers() }"
	files["lycaon/internal/layeredfs/recovery/stacked_promote.go"] = "package recovery\nfunc resolveStackedPromotionPlan(c *Coordinator) { c.OpenCheckpointChainLayers() }"
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-folder-references")
	result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Passes, 0)

	files["lycaon/"+caller] += `type other struct{}
func (other) ReferencedBranchNames() {}
func bypass(o other, q *db.Queries) {
	w.ReconcileSandboxRoots(o.ReferencedBranchNames)
	run := w.ReconcileStaleSandboxes
	run(o.ReferencedBranchNames)
	clear := q.ClearWorkerJobWorkspaceRoot
	clear()
	workerrecords.ReleaseBranchReference(q)
}
`
	files["lycaon/internal/workspace/remove.go"] = `package workspace
import "os"
func remove(m Manager) {
	stageWorkerRemoval()
	removeReleasedTree()
	removeVerifiedTree()
	drop := os.RemoveAll
	_ = drop("unchecked")
	m.releaseBranchRuntime()
	settle := m.settleBranchRuntime
	settle()
	_ = (*os.Root).Remove
	_ = (*os.Root).RemoveAll
	removeEmptySkeleton()
	removeBranchLock()
	new(exclusiveBranch).removeHeldLocks()
	withdrawEmptyRecord()
}
`
	files["lycaon/"+caller] += `func release(d branchDisposal) { _ = d.releaseVerifiedBranch }
func bypassBinding(q *db.Queries) {
	q.BindWorkerRoundStart()
	_ = q.SetWorkerJobWorkspace
}
`
	const replay = "internal/layeredfs/recovery/read.go"
	files["lycaon/"+replay] = `package recovery
func read(c *Coordinator) {
	rebuild := c.RecoverWorkerView
	rebuild()
	c.ApplyCheckpointToView()
	applySingleEntryToView()
	c.ProveWorkerRelease()
	move := new(WorkingProof).MoveToRemoving
	move()
	new(WorkingProof).retireBacking()
	clearDirEntries()
	_ = c.OpenCheckpointChainLayers
}
`
	const state = "internal/workspace/bypass.go"
	files["lycaon/"+state] = `package workspace
type other struct{ Settled bool }
func guess(m JobMeta, p folderRelease, o other) bool {
	if m.SnapshotComplete || o.Settled { return true }
	if p.Evicted { return true }
	return m.Settled
}
func lose(m *Manager) {
	removeBranchMetadata()
	m.releaseBranchRetention()
	JobMeta{}.permitsCopyRemoval()
	EvictJobTree()
	branchStorage{}.evictCheckpointStorage()
}
func parents(m JobMeta) []string { return m.ParentCheckpointIDs }
`
	result = invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 36)
	expectAt := func(file string, line int, key string) {
		t.Helper()
		wantFile := "lycaon/" + file
		col := 0
		for _, v := range result.Violations {
			if v.File == wantFile && v.Line == line && v.Key == key {
				col = v.Column
				break
			}
		}
		invariantstest.ExpectSite(t, result.Violations, wantFile, line, col, invariants.ID{Call: "check", Finding: "violation", Key: key})
	}
	expectAt(replay, 12, replay+":read:OpenCheckpointChainLayers")
	expectAt(state, 15, state+":parents:ParentCheckpointIDs")
	expectAt(caller, 25, caller+":bypassBinding:BindWorkerRoundStart")
	expectAt(caller, 26, caller+":bypassBinding:SetWorkerJobWorkspace")
	expectAt(replay, 7, replay+":read:ProveWorkerRelease")
	expectAt(replay, 8, replay+":read:MoveToRemoving")
	expectAt(replay, 10, replay+":read:retireBacking")
	expectAt(replay, 11, replay+":read:clearDirEntries")
	expectAt(state, 9, state+":lose:removeBranchMetadata")
	expectAt(state, 10, state+":lose:releaseBranchRetention")
	expectAt(state, 11, state+":lose:permitsCopyRemoval")
	expectAt(state, 12, state+":lose:EvictJobTree")
	expectAt(state, 13, state+":lose:evictCheckpointStorage")
	expectAt(state, 4, state+":guess:SnapshotComplete")
	expectAt(state, 5, state+":guess:Evicted")
	expectAt(state, 6, state+":guess:Settled")
	expectAt(caller, 23, caller+":release:releaseVerifiedBranch")
	expectAt(replay, 3, replay+":read:RecoverWorkerView")
	expectAt(replay, 5, replay+":read:ApplyCheckpointToView")
	expectAt(replay, 6, replay+":read:applySingleEntryToView")
	expectAt(caller, 16, caller+":bypass")
	expectAt(caller, 17, caller+":bypass")
	expectAt(caller, 19, caller+":bypass:ClearWorkerJobWorkspaceRoot")
	expectAt(caller, 21, caller+":bypass:ReleaseBranchReference")
	const remove = "internal/workspace/remove.go"
	expectAt(remove, 9, remove+":remove:releaseBranchRuntime")
	expectAt(remove, 10, remove+":remove:settleBranchRuntime")
	expectAt(remove, 12, remove+":remove:Remove")
	expectAt(remove, 13, remove+":remove:RemoveAll")
	expectAt(remove, 14, remove+":remove:removeEmptySkeleton")
	expectAt(remove, 15, remove+":remove:removeBranchLock")
	expectAt(remove, 16, remove+":remove:removeHeldLocks")
	expectAt(remove, 17, remove+":remove:withdrawEmptyRecord")
	for i, method := range []string{"stageWorkerRemoval", "removeReleasedTree", "removeVerifiedTree", "RemoveAll"} {
		expectAt("internal/workspace/remove.go", 4+i, "internal/workspace/remove.go:remove:"+method)
	}
}

func TestWorkerSettledChangeProof(t *testing.T) {
	t.Parallel()
	const summaryFile = "internal/session/workeroutcomes/proof.go"
	const summary = "lycaon/" + summaryFile
	const workerFile = "internal/worker/settle.go"
	const settlement = "lycaon/" + workerFile
	files := map[string]string{
		"lycaon/pkg/api/status.go":             "package api\nconst WorkerSummaryStatusNeedsDecision = \"decision\"",
		"lycaon/internal/workspace/inspect.go": "package workspace\nfunc InspectBranch() {}",
		settlement: `package worker
import tree "github.com/lycaon/lycaon/internal/workspace"
type BranchService struct{}
func (*BranchService) inspectRound() { tree.InspectBranch() }
func (b *BranchService) prepareCompletion() { b.inspectRound() }
func (b *BranchService) keepChanges() { b.inspectRound() }
func verifyDisposedTree() { tree.InspectBranch() }
type branchDisposal struct{}
func (branchDisposal) releaseFolder() { tree.InspectBranch() }
`,
		summary: `package workeroutcomes
import wire "github.com/lycaon/lycaon/pkg/api"
type SummaryVerification interface { Revision() }
type Summaries struct { inspectEntries func(); verification SummaryVerification }
func (m *Summaries) LiveProof() { m.inspectEntries(); m.verification.Revision() }
func (m *Summaries) committedProof() {}
func (m *Summaries) Append(status string) {
	if status == string(wire.WorkerSummaryStatusNeedsDecision) { m.LiveProof() } else { m.committedProof() }
}
type unrelated struct { inspectEntries func() }
func (u unrelated) inspectRound() { u.inspectEntries() }
`,
	}
	const deltaFile = "internal/layeredfs/consumer/delta.go"
	const delta = "lycaon/" + deltaFile
	files["lycaon/internal/layeredfs/core.go"] = "package layeredfs\ntype Core struct{}\nfunc (*Core) EnumerateChanges(bool){}"
	files[delta] = `package consumer
import fs "github.com/lycaon/lycaon/internal/layeredfs"
type Engine struct{core *fs.Core}
func(e *Engine) collectChangeDelta(){e.core.EnumerateChanges(false)}
func(e *Engine) SurveyBranch(){e.collectChangeDelta()}
func(e *Engine) ComputeDivergence(){e.core.EnumerateChanges(true)}
`
	const flushFile = "internal/layeredfs/adapter/eagercopy_sync.go"
	files["lycaon/"+flushFile] = `package adapter
import fs "github.com/lycaon/lycaon/internal/layeredfs"
type statCapture struct{}
func (*statCapture) reconcileCoreEntries(core *fs.Core) { core.EnumerateChanges(false) }
`
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-settled-change-proof")
	result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Passes, 0)

	files[settlement] += `func replay(b *BranchService) {
	_ = tree.InspectBranch
	b.inspectRound()
}
`
	files[summary] += `func (m *Summaries) repeat() {
	_ = m.inspectEntries
	m.verification.Revision()
}
`
	files[summary] = strings.Replace(files[summary], "else { m.committedProof()", "else { m.LiveProof()", 1)
	files[delta] += `func(e *Engine) report(flag bool){
e.core.EnumerateChanges(false)
e.core.EnumerateChanges(flag)
_=e.core.EnumerateChanges
e.collectChangeDelta()
}
`
	files["lycaon/"+flushFile] += "func (*statCapture) settle(core *fs.Core) { core.EnumerateChanges(false) }\n"
	result = invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 10)
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+flushFile, 5, 50, invariants.ID{Call: "check", Finding: "violation", Key: flushFile + ":(*statCapture).settle:EnumerateChanges"})
	for _, line := range []int{8, 9} {
		invariantstest.ExpectSite(t, result.Violations, "lycaon/"+deltaFile, line, 8, invariants.ID{Call: "check", Finding: "violation", Key: deltaFile + ":(*Engine).report:EnumerateChanges"})
	}
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+deltaFile, 10, 10, invariants.ID{Call: "check", Finding: "violation", Key: deltaFile + ":(*Engine).report:EnumerateChanges"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+deltaFile, 11, 3, invariants.ID{Call: "check", Finding: "violation", Key: deltaFile + ":(*Engine).report:collectChangeDelta"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+workerFile, 11, 11, invariants.ID{Call: "check", Finding: "violation", Key: workerFile + ":replay:InspectBranch"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+workerFile, 12, 4, invariants.ID{Call: "check", Finding: "violation", Key: workerFile + ":replay:inspectRound"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+summaryFile, 8, 88, invariants.ID{Call: "check", Finding: "violation", Key: summaryFile + ":(*Summaries).Append:LiveProof"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+summaryFile, 13, 6, invariants.ID{Call: "check", Finding: "violation", Key: summaryFile + ":(*Summaries).repeat:inspectEntries"})
	invariantstest.ExpectSite(t, result.Violations, "lycaon/"+summaryFile, 14, 17, invariants.ID{Call: "check", Finding: "violation", Key: summaryFile + ":(*Summaries).repeat:Revision"})
}

func TestWorkerRemovalProofs(t *testing.T) {
	t.Parallel()
	files := map[string]string{
		"lycaon/internal/workspace/branch_removal.go": "package workspace\nfunc removeVerifiedTree(verifiedTree) error { return nil }",
		"lycaon/internal/workspace/branch_release.go": `package workspace
type verifiedTree struct{ root, identity string }
func (verifiedTree) validate() error { return nil }
func removeReleasedTree(id string) {
	_ = removeVerifiedTree(verifiedTree{root: "gone"})
	_ = removeVerifiedTree(verifiedTree{root: "tree", identity: id})
}`,
		"lycaon/internal/workspace/branch_inspection.go": `package workspace
func accountBranchFiles(id string) verifiedTree { return verifiedTree{root: "tree", identity: id} }`,
		"lycaon/internal/workspace/branch_create.go": `package workspace
type Manager struct{}
func (*Manager) createBranchSkeleton(id string) { _ = verifiedTree{root: "new", identity: id} }`,
		"lycaon/internal/workspace/unfinished.go": `package workspace
func (*Manager) DiscardUnboundBranch(id string) { _ = verifiedTree{root: "unfinished", identity: id}.validate() }`,
		"lycaon/internal/workspace/evict.go": `package workspace
type Binding struct{}
func evictTree(id string) { _ = removeVerifiedTree(verifiedTree{root: "moved", identity: id}) }
func (*Manager) rebuildWorkerWorkspace(id string) { _ = removeVerifiedTree(verifiedTree{root: "moved", identity: id}) }
func (*Binding) withdrawReplacement(id string) { _ = verifiedTree{root: "replacement", identity: id} }`,
	}
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-branches-are-removed-with-consent")
	invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)

	const sweep = "internal/workspace/sweep.go"
	files["lycaon/"+sweep] = `package workspace
func sweep(id string) {
	_ = verifiedTree{}
	_ = verifiedTree{root: "gone"}
	_ = removeVerifiedTree(verifiedTree{root: "tree", identity: id})
	_ = removeVerifiedTree(verifiedTree{"tree", id})
}
`
	result := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 2)
	for _, line := range []int{5, 6} {
		invariantstest.ExpectSite(t, result.Violations, "lycaon/"+sweep, line, 25, invariants.ID{Call: "check", Finding: "violation", Key: sweep + ":sweep"})
	}
}
