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
		"lycaon/internal/workspace/evict_checkpoint.go": "package workspace\nfunc EvictVerifiedCheckpointBranch() { evictTree() }",
		"lycaon/internal/workspace/reconcile_roots.go":  "package workspace\nfunc removeUnownedBranch() { removeJobSandboxTreeAndMeta() }",
		"lycaon/internal/worker/branch_disposal.go": `package worker
import (
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/workerrecords"
)
func releaseBranch(q *db.Queries) { workerrecords.ReleaseBranchReference(q) }
func releaseRetiredPreparation(q *db.Queries) { workerrecords.ReleaseBranchReference(q) }
`,
	}
	for name, body := range map[string]string{
		"branch_release": `import "os"
func removeVerifiedTree() { _ = os.RemoveAll("tree") }
func removeBranchMetadata() { _ = os.RemoveAll("metadata") }
func removeReleasedTree() { removeVerifiedTree() }`,
		"evict": `import "os"
func evictTree() { removeEvictedTree() }
func removeEvictedTree() { removeVerifiedTree(); _ = os.RemoveAll("base") }
func RebuildWorkerWorkspace() { removeReleasedTree() }`,
		"reconcile": `import "os"
func reconcileStaleSandboxCandidate() { removeJobSandboxTreeAndMeta() }
func removeJobSandboxTreeAndMeta() { removeReleasedTree() }
func reconcileOrphanMetaCandidate() { _ = os.RemoveAll("metadata") }`,
		"branch_create": "func createBranchSkeleton() { removeReleasedTree() }",
		"overlay_copy":  "func DestroyWorkerWorkspace() { removeReleasedTree() }",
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
func remove() {
	removeEvictedTree()
	removeReleasedTree()
	removeVerifiedTree()
	drop := os.RemoveAll
	_ = drop("unchecked")
}
`
	result = invariants.Evaluate(invariantstest.Fixture(t, files), rule)
	invariantstest.Expect(t, result, invariantstest.Violates, 8)
	invariantstest.ExpectSite(t, result.Violations, caller, 16, caller+":bypass")
	invariantstest.ExpectSite(t, result.Violations, caller, 17, caller+":bypass")
	invariantstest.ExpectSite(t, result.Violations, caller, 19, caller+":bypass:ClearWorkerJobWorkspaceRoot")
	invariantstest.ExpectSite(t, result.Violations, caller, 21, caller+":bypass:ReleaseBranchReference")
	for i, method := range []string{"removeEvictedTree", "removeReleasedTree", "removeVerifiedTree", "RemoveAll"} {
		invariantstest.ExpectSite(t, result.Violations, "internal/workspace/remove.go", 4+i, "internal/workspace/remove.go:remove:"+method)
	}
}
