package workspace

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInterruptedBranchCreation(t *testing.T) {
	root := filepath.Join(t.TempDir(), "worker")
	layout := SandboxLayout{Roots: []projectroot.RootRef{
		{ID: "root-id", Label: "main", Path: "/example/project", IsPrimary: true},
	}}
	_, err := new(Manager).createBranchSkeleton(t.Context(), root, layout, "worker")
	testutil.FailErr(t, "create branch before copying", err)
	metaDir := enginepaths.MetaDirForBranchRoot(root)
	meta, err := LoadJobMeta(metaDir)
	testutil.FailErr(t, "read interrupted metadata", err)
	if meta.SnapshotComplete || len(meta.Roots) != 1 || meta.Roots[0].ID != layout.Roots[0].ID {
		t.Fatalf("unexpected unfinished state: %+v", meta)
	}
	raw, err := os.ReadFile(jobMetaPath(metaDir))
	testutil.FailErr(t, "capture branch record", err)
	t.Logf("record=%s", base64.StdEncoding.EncodeToString(raw))
}
