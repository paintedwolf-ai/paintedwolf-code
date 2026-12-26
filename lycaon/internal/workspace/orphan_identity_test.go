package workspace_test

import (
	"os"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestOrphanSweepRequiresAbsentBranch(t *testing.T) {
	root, primary := t.TempDir(), t.TempDir()
	job := enginepaths.JobBranchDir(root, primary, "branch")
	meta := enginepaths.MetaDirForBranchRoot(job)
	if err := os.MkdirAll(meta, 0o700); err != nil {
		t.Fatalf("seed worker metadata: %v", err)
	}
	if err := os.Symlink(job, job); err != nil {
		t.Fatalf("make worker path unreadable: %v", err)
	}
	sweep := func() (int, error) {
		return workspace.ReconcileStaleSandboxes(t.Context(), root, primary, nil, retainedJobIDs(nil))
	}
	n, sweepErr := sweep()
	if _, err := os.Stat(meta); err != nil || n != 0 {
		t.Fatalf("unresolved branch lost metadata: stat %v, removed %d, sweep %v", err, n, sweepErr)
	}
	if err := os.Remove(job); err != nil {
		t.Fatalf("remove worker link: %v", err)
	}
	if n, err := sweep(); n != 1 || err != nil {
		t.Fatalf("absent branch retained metadata: removed %d, sweep %v", n, err)
	}
}
