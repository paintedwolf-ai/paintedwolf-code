package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkerFolderOwnership(t *testing.T) {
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
		"lycaon/internal/layeredfs/recovery/recover.go": `package recovery
type Coordinator struct{}
func (c Coordinator) RecoverWorkerView() { recoverWorkerView(c) }
func recoverWorkerView(c Coordinator) { reconstructViewFromManifest(c) }`,
		"lycaon/internal/layeredfs/recovery/recover_helpers.go": `package recovery
func reconstructViewFromManifest(c Coordinator) { c.ApplyCheckpointToView() }`,
		"lycaon/internal/layeredfs/recovery/reconstruct.go": `package recovery
func (Coordinator) ApplyCheckpointToView() { applyCheckpointToView() }
func applyCheckpointToView() { applySingleEntryToView() }
func applySingleEntryToView() {}`,
		"lycaon/" + caller: allowed,
		"lycaon/internal/db/query.go": `package db
type Queries struct{}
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
		"lycaon/internal/workspacebaseline/proof.go": "package workspacebaseline\nfunc VerifyDisposal() {}",
		"lycaon/internal/workspace/branch_inspection.go": `package workspace
import "github.com/lycaon/lycaon/internal/workspacebaseline"
func ReconcileStaleSandboxes(read func()) { read() }
func ReconcileSandboxRoots(read func()) { read() }
func InspectBranch() { viewChanges(); accountBranchFiles() }
func viewChanges() {}
func accountBranchFiles() { workspacebaseline.VerifyDisposal() }
`,
		"lycaon/internal/workspace/evict_checkpoint.go": `package workspace
import "github.com/lycaon/lycaon/internal/layeredfs/recovery"
func EvictVerifiedCheckpointBranch() { evictTree() }
func RebuildWorkerWorkspaceFromCheckpoint(c recovery.Coordinator) { c.RecoverWorkerView() }`,
		"lycaon/internal/workspace/reconcile_roots.go": "package workspace\nfunc removeUnownedBranch() { removeJobSandboxTreeAndMeta() }",
		"lycaon/internal/worker/branch_disposal.go": `package worker
import (
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workerrecords"
)
type SQLStore struct{}
func (s SQLStore) releaseFolder(q *db.Queries) { s.releaseVerifiedBranch(q) }
func (s SQLStore) releaseVerifiedBranch(q *db.Queries) { workerrecords.ReleaseBranchReference(q) }
`,
	}
	for name, body := range map[string]string{
		"folder_state": `type JobMeta struct{ SnapshotComplete, Settled bool }
type folderRelease struct{ Evicted bool }
func (m JobMeta) folderState() bool { return m.SnapshotComplete || m.Settled }`,
		"branch_release": `import "os"
func removeVerifiedTree() { _ = os.RemoveAll("tree") }
func removeBranchMetadata() { _ = os.RemoveAll("metadata") }
func removeReleasedTree() { removeVerifiedTree() }`,
		"evict": `import "os"
func evictTree() { removeEvictedTree() }
func removeEvictedTree() { removeVerifiedTree(); _ = os.RemoveAll("base"); new(folderRelease).Evicted = true }
func RebuildWorkerWorkspace() { removeReleasedTree() }`,
		"reconcile": `import "os"
func reconcileStaleSandboxCandidate() { removeJobSandboxTreeAndMeta() }
func removeJobSandboxTreeAndMeta() { removeReleasedTree() }
func reconcileOrphanMetaCandidate() { _ = os.RemoveAll("metadata") }`,
		"branch_create": "func createBranchSkeleton() { removeReleasedTree() }",
		"overlay_copy": `type Manager struct{}
func (m Manager) DestroyWorkerWorkspace() { m.settleBranchRuntime(); removeReleasedTree() }
func (m Manager) releaseBranchRuntime() {}`,
		"reconcile_views": `func (m Manager) SettleBranchRuntime() { m.settleBranchRuntime() }
func (m Manager) settleBranchRuntime() { m.releaseBranchRuntime() }`,
		"placement": `import "os"
func forgetPlacedBranch() { _ = os.RemoveAll("record") }`,
		"materialized_branch": `import "os"
func settleEvictedMaterializedView() { _ = os.RemoveAll("backing") }
func reopenMaterializedBranch() { _ = os.RemoveAll("backing") }`,
	} {
		files["lycaon/internal/workspace/"+name+".go"] = "package workspace\n" + body
	}
	rule := invariantstest.Rule(t, forbiddencalls.Family, "worker-folder-ownership")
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
	removeEvictedTree()
	removeReleasedTree()
	removeVerifiedTree()
	drop := os.RemoveAll
	_ = drop("unchecked")
	m.releaseBranchRuntime()
	settle := m.settleBranchRuntime
	settle()
}
`
	files["lycaon/"+caller] += `func release(s SQLStore) { _ = s.releaseVerifiedBranch }
`
	const replay = "internal/layeredfs/recovery/read.go"
	files["lycaon/"+replay] = `package recovery
func read(c Coordinator) {
	rebuild := c.RecoverWorkerView
	rebuild()
	c.ApplyCheckpointToView()
	applySingleEntryToView()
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
`
	result = invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 17)
	invariantstest.ExpectSite(t, result.Violations, state, 4, state+":guess:SnapshotComplete")
	invariantstest.ExpectSite(t, result.Violations, state, 5, state+":guess:Evicted")
	invariantstest.ExpectSite(t, result.Violations, state, 6, state+":guess:Settled")
	invariantstest.ExpectSite(t, result.Violations, caller, 23, caller+":release:releaseVerifiedBranch")
	invariantstest.ExpectSite(t, result.Violations, replay, 3, replay+":read:RecoverWorkerView")
	invariantstest.ExpectSite(t, result.Violations, replay, 5, replay+":read:ApplyCheckpointToView")
	invariantstest.ExpectSite(t, result.Violations, replay, 6, replay+":read:applySingleEntryToView")
	invariantstest.ExpectSite(t, result.Violations, caller, 16, caller+":bypass")
	invariantstest.ExpectSite(t, result.Violations, caller, 17, caller+":bypass")
	invariantstest.ExpectSite(t, result.Violations, caller, 19, caller+":bypass:ClearWorkerJobWorkspaceRoot")
	invariantstest.ExpectSite(t, result.Violations, caller, 21, caller+":bypass:ReleaseBranchReference")
	const remove = "internal/workspace/remove.go"
	invariantstest.ExpectSite(t, result.Violations, remove, 9, remove+":remove:releaseBranchRuntime")
	invariantstest.ExpectSite(t, result.Violations, remove, 10, remove+":remove:settleBranchRuntime")
	for i, method := range []string{"removeEvictedTree", "removeReleasedTree", "removeVerifiedTree", "RemoveAll"} {
		invariantstest.ExpectSite(t, result.Violations, "internal/workspace/remove.go", 4+i, "internal/workspace/remove.go:remove:"+method)
	}
}
