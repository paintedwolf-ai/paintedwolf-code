package workspace_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func recordedLane(t *testing.T) (string, workspace.JobMeta) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "lane")
	meta := workspace.JobMeta{
		Roots:              []workspace.JobMetaRoot{{ID: "app", Path: t.TempDir(), Label: "app", IsPrimary: true}},
		SnapshotComplete:   true,
		JobMetaPreparation: workspace.JobMetaPreparation{PreparationKind: adapter.PreparationMaterialized},
		JobMetaLineage:     workspace.JobMetaLineage{ParentCheckpointIDs: []string{"base"}},
	}
	testutil.FailErr(t, "record lane", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), meta))
	return root, meta
}

func TestLaneLossRequiresAMissingTreeAndNoPublication(t *testing.T) {
	root, meta := recordedLane(t)
	check := func(want workspace.BranchOrigin) {
		t.Helper()
		origin, err := workspace.ReadBranchOrigin(root)
		testutil.FailErr(t, "read lane origin", err)
		if origin != want {
			t.Fatalf("origin %+v, want %v", origin, want)
		}
	}
	check(workspace.BranchLost)
	start, err := workspace.BranchStartsFrom(root, nil)
	if err != nil || !slices.Equal(start, []string{"base"}) {
		t.Fatalf("lost branch inherited %v, %v", start, err)
	}
	dir := enginepaths.MetaDirForBranchRoot(root)
	meta.LastPublishedCheckpointID = "first"
	testutil.FailErr(t, "record publication", workspace.WriteJobMeta(dir, meta))
	check(workspace.BranchRecoverable)
	testutil.FailErr(t, "restore tree", os.Mkdir(root, 0o700))
	check(workspace.BranchPresent)
	meta.LastPublishedCheckpointID = ""
	meta.SnapshotComplete = false
	testutil.FailErr(t, "record interrupted preparation", workspace.WriteJobMeta(dir, meta))
	if origin, err := workspace.ReadBranchOrigin(root); !errors.Is(err, workspace.ErrBranchRetained) || origin != workspace.BranchUnknown {
		t.Fatalf("interrupted preparation read as %+v, %v", origin, err)
	}
	root, _ = recordedLane(t)
	testutil.FailErr(t, "replace tree", os.WriteFile(root, []byte("retained"), 0o600))
	if origin, err := workspace.ReadBranchOrigin(root); !errors.Is(err, workspace.ErrBranchRetained) || origin != workspace.BranchUnknown {
		t.Fatalf("replaced folder read as %+v, %v", origin, err)
	}
}

func TestLaneHistoryStopsAtAHeldCheckpointOrRefusesACycle(t *testing.T) {
	root, meta := recordedLane(t)
	meta.LastPublishedCheckpointID = "new"
	meta.CheckpointStoreDir = t.TempDir()
	testutil.FailErr(t, "record publication", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(root), meta))
	for id, parent := range map[string]string{"new": "old", "old": "new"} {
		dir := filepath.Join(meta.CheckpointStoreDir, "checkpoints", id)
		testutil.FailErr(t, "checkpoint folder", os.MkdirAll(dir, 0o700))
		raw, err := json.Marshal(checkpoint.Manifest{
			FormatVersion: checkpoint.FormatVersion, WorkerID: "worker", CheckpointID: id, ParentCheckpoints: []string{parent},
		})
		testutil.FailErr(t, "encode history", err)
		testutil.FailErr(t, "record history", os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o600))
	}
	start, err := workspace.BranchStartsFrom(root, func(id string) bool { return id == "old" })
	if err != nil || !slices.Equal(start, []string{"old"}) {
		t.Fatalf("held start = %v, %v", start, err)
	}
	start, err = workspace.BranchStartsFrom(root, func(string) bool { return false })
	if len(start) != 0 || !errors.Is(err, checkpoint.ErrInvalidManifest) {
		t.Fatalf("cycle started from %v, %v", start, err)
	}
}
