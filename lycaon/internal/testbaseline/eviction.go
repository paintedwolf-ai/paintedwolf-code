package testbaseline

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
)

// StageCopyEviction starts a recovery fixture at the durable boundary
// between moving a published tree out of service and clearing its storage.
func StageCopyEviction(t testing.TB, mgr *workspace.Manager, root string) {
	t.Helper()
	ctx := t.Context()
	testutil.FailErr(t, "disconnect copy", mgr.SettleBranchRuntime(ctx, root, nil).Report())
	dir := enginepaths.MetaDirForBranchRoot(root)
	meta, err := workspace.LoadJobMeta(dir)
	testutil.FailErr(t, "read preparation", err)
	if meta.PreparationKind != adapter.PreparationMaterialized || meta.LastPublishedCheckpointID == "" {
		t.Fatalf("expected a published copy, got %+v", meta)
	}
	id, err := fspath.EntryIdentity(root)
	testutil.FailErr(t, "identify copy", err)
	digest, _, err := workspacebaseline.ReleasedDigest(ctx, root, nil)
	testutil.FailErr(t, "read copy", err)
	record, err := json.Marshal(map[string]any{
		"snapshot_complete": false, "runtime_settled": true,
		"release": map[string]string{"identity": id, "digest": digest},
	})
	testutil.FailErr(t, "encode interrupted eviction", err)
	decoder := json.NewDecoder(bytes.NewReader(record))
	decoder.DisallowUnknownFields()
	testutil.FailErr(t, "load interrupted eviction", decoder.Decode(&meta))
	testutil.FailErr(t, "stage release", workspace.WriteJobMeta(dir, meta))
	removing := filepath.Join(dir, enginepaths.WorkerRemoving.Name())
	testutil.FailErr(t, "create staging directory", os.MkdirAll(removing, 0o700))
	target := filepath.Join(filepath.Base(dir), enginepaths.WorkerRemoving.Name(), "tree")
	defer fseffect.ReleaseCachedParents(filepath.Dir(root))
	testutil.FailErr(t, "stage tree", fseffect.RenameGuarded(filepath.Dir(root), filepath.Base(root), target, id))
}
