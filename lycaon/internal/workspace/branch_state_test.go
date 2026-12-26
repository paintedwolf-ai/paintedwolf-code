package workspace_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestBranchAvailabilityDuringEvictionAndRestore(t *testing.T) {
	root := filepath.Join(t.TempDir(), "lane")
	metaDir := enginepaths.MetaDirForBranchRoot(root)
	meta := workspace.JobMeta{
		Roots:          []workspace.JobMetaRoot{{ID: "app", Path: t.TempDir(), Label: "app", IsPrimary: true}},
		JobMetaLineage: workspace.JobMetaLineage{ParentCheckpointIDs: []string{"base"}},
	}
	check := func(want workspace.BranchAvailability, held bool, chain ...string) {
		t.Helper()
		branch, err := workspace.BranchWorkspaceState(root)
		testutil.FailErr(t, "read branch", err)
		if branch.Availability != want || branch.NeedsRecovery() != held || !slices.Equal(branch.Chain, chain) {
			t.Fatalf("branch = %+v, want availability %d, held %v, origin %v", branch, want, held, chain)
		}
		layout, err := workspace.LoadBranchLayout(root)
		if want == workspace.BranchPresent {
			if err != nil || len(layout.Roots) != 1 || layout.Roots[0].ID != "app" {
				t.Fatalf("restored branch = %+v, %v", layout, err)
			}
		} else if err == nil {
			t.Fatalf("tool call opened unavailable branch %d", want)
		}
	}

	check(workspace.BranchAbsent, true)
	testutil.FailErr(t, "make branch", os.Mkdir(root, 0o700))
	check(workspace.BranchUnknown, true)
	testutil.FailErr(t, "record start", workspace.WriteJobMeta(metaDir, meta))
	check(workspace.BranchLost, false, "base")
	testutil.FailErr(t, "lose empty view", os.Remove(root))
	check(workspace.BranchLost, false, "base")
	meta.LastPublishedCheckpointID = "saved"
	testutil.FailErr(t, "record checkpoint", workspace.WriteJobMeta(metaDir, meta))
	check(workspace.BranchEvicted, false, "base")
	testutil.FailErr(t, "start rebuild", os.Mkdir(root, 0o700))
	check(workspace.BranchEvicted, false, "base")
	testutil.FailErr(t, "replace empty directory", os.Remove(root))
	testutil.FailErr(t, "block the mount point", os.WriteFile(root, []byte("keep"), 0o600))
	if state, err := workspace.BranchWorkspaceState(root); err == nil || !state.NeedsRecovery() {
		t.Fatalf("damaged mount point = %+v, %v", state, err)
	}
	testutil.FailErr(t, "remove obstruction", os.Remove(root))
	testutil.FailErr(t, "restore mount point", os.Mkdir(root, 0o700))
	meta.SnapshotComplete = true
	testutil.FailErr(t, "complete rebuild", workspace.WriteJobMeta(metaDir, meta))
	check(workspace.BranchPresent, false, "base")
}
