package sourceledger

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestInventoryOmissionDoesNotEstablishTrackedFileDeletion(t *testing.T) {
	for _, rel := range []string{".paintedwolf/blueprints/plan.md", ".paintedwolf-dev/blueprints/plan.md", "ignored/output.txt", "beyond-budget/source.txt"} {
		t.Run(rel, func(t *testing.T) {
			store, ctx, root := openLedgerOnDisk(t)
			// This immutable publication cannot name the explicitly tracked file.
			snapshot, err := store.Snapshots.Ensure(ctx, sourcesnapshot.Request{Roots: snapshotRoots(onDiskRoots(root))})
			testutil.FailErr(t, "capture omitted-file manifest", err)
			trackRootFile(t, store, ctx, root, rel, "before\n")
			testutil.FailErr(t, "seed tracking boundary", store.Inventory.seedTrackingBoundary(ctx, "p1"))
			head, err := store.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{ProjectID: "p1", BranchID: sourcebranch.Trunk.String(), RootID: "r1", Path: rel})
			testutil.FailErr(t, "read tracked head", err)
			for _, changed := range []bool{false, true} {
				if changed {
					writeRootFile(t, root, rel, "after\n")
				}
				out, err := store.Inventory.reconcileSnapshot(ctx, "p1", snapshot, onDiskRoots(root), nil, observationCause{})
				testutil.FailErr(t, "reconcile omitted file", err)
				want := 0
				if changed {
					want = 1
				}
				if out.recorded != want {
					t.Fatalf("changed=%v recorded=%d, want %d", changed, out.recorded, want)
				}
				current, err := store.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{ProjectID: "p1", BranchID: sourcebranch.Trunk.String(), RootID: "r1", Path: rel})
				testutil.FailErr(t, "read reconciled head", err)
				if current.FileID != head.FileID || api.SourceVersionState(current.State) != api.SourceVersionStateContent {
					t.Fatalf("omission replaced or deleted tracked identity: %+v", current)
				}
			}
			testutil.FailErr(t, "delete tracked file", os.Remove(filepath.Join(root, filepath.FromSlash(rel))))
			out, err := store.Inventory.reconcileSnapshot(ctx, "p1", snapshot, onDiskRoots(root), nil, observationCause{})
			testutil.FailErr(t, "reconcile true deletion", err)
			deleted, err := store.queries.GetSourceBranchHeadByFile(ctx, db.GetSourceBranchHeadByFileParams{ProjectID: "p1", BranchID: sourcebranch.Trunk.String(), FileID: head.FileID})
			testutil.FailErr(t, "read deleted identity", err)
			if out.recorded != 1 || api.SourceVersionState(deleted.State) != api.SourceVersionStateAbsent {
				t.Fatalf("direct deletion recorded=%d head=%+v", out.recorded, deleted)
			}
		})
	}
}

// A manifest captured before a recorded write cannot establish that the file
// reverted; only the live file can.
func TestStaleInventoryManifestDoesNotRevertNewerHead(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	writeRootFile(t, root, "a.txt", "original\n")
	snapshot, err := store.Snapshots.Ensure(ctx, sourcesnapshot.Request{Roots: snapshotRoots(onDiskRoots(root))})
	testutil.FailErr(t, "capture manifest before the write", err)
	trackRootFile(t, store, ctx, root, "a.txt", "edited\n")
	testutil.FailErr(t, "seed tracking boundary", store.Inventory.seedTrackingBoundary(ctx, "p1"))
	head, err := store.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{ProjectID: "p1", BranchID: sourcebranch.Trunk.String(), RootID: "r1", Path: "a.txt"})
	testutil.FailErr(t, "read recorded head", err)

	out, err := store.Inventory.reconcileSnapshot(ctx, "p1", snapshot, onDiskRoots(root), nil, observationCause{})
	testutil.FailErr(t, "reconcile stale manifest", err)
	current, err := store.queries.GetSourceBranchHeadByFile(ctx, db.GetSourceBranchHeadByFileParams{ProjectID: "p1", BranchID: sourcebranch.Trunk.String(), FileID: head.FileID})
	testutil.FailErr(t, "read head after stale reconcile", err)
	if out.recorded != 0 || current.VersionID != head.VersionID {
		t.Fatalf("stale manifest recorded=%d head=%+v, want the recorded write kept", out.recorded, current)
	}

	writeRootFile(t, root, "a.txt", "outside\n")
	out, err = store.Inventory.reconcileSnapshot(ctx, "p1", snapshot, onDiskRoots(root), nil, observationCause{})
	testutil.FailErr(t, "reconcile outside edit", err)
	current, err = store.queries.GetSourceBranchHeadByFile(ctx, db.GetSourceBranchHeadByFileParams{ProjectID: "p1", BranchID: sourcebranch.Trunk.String(), FileID: head.FileID})
	testutil.FailErr(t, "read head after outside edit", err)
	if out.recorded != 1 || current.ContentSha256 != sourceblob.ContentSHA([]byte("outside\n")) {
		t.Fatalf("outside edit recorded=%d head=%+v, want the live bytes", out.recorded, current)
	}
}

func TestReconcileSnapshotSkipsTrackedDirectoryHeads(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(root, "src"), 0o755))
	mustRecord(t, store, ctx, RecordInput{
		RecordLocation: RecordLocation{RootID: "r1", Path: "src", EntryKind: EntryKindDirectory},
		ProjectID:      "p1", Origin: api.SourceChangeOriginAgent, Op: api.SourceChangeOpCreate,
		ToolName: "mkdir",
	})
	trackRootFile(t, store, ctx, root, "src/main.py", "print('ok')\n")
	testutil.FailErr(t, "seed tracking boundary", store.Inventory.seedTrackingBoundary(ctx, "p1"))
	snapshot, err := store.Snapshots.Ensure(ctx, sourcesnapshot.Request{Roots: snapshotRoots(onDiskRoots(root))})
	testutil.FailErr(t, "capture manifest", err)

	out, err := store.Inventory.reconcileSnapshot(ctx, "p1", snapshot, onDiskRoots(root), nil, observationCause{})
	testutil.FailErr(t, "reconcile snapshot with tracked directory", err)
	if out.recorded != 0 {
		t.Fatalf("recorded = %d, want 0 (directory head must not reconcile as deleted file)", out.recorded)
	}
	dirHead, err := store.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
		ProjectID: "p1", BranchID: sourcebranch.Trunk.String(), RootID: "r1", Path: "src",
	})
	testutil.FailErr(t, "read directory head", err)
	if api.SourceVersionState(dirHead.State) != api.SourceVersionStateDirectory {
		t.Fatalf("directory head state = %q, want directory", dirHead.State)
	}
}
