package recovery_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A rebuilt workspace holds what the checkpoint recorded, whatever kind of entry the project
// holds at each path by then.
func TestCheckpointEntryReplacesAnyKindTheViewHolds(t *testing.T) {
	fx := newRecoveryFixture(t)
	kinds := []layeredfs.EntryKind{layeredfs.EntryAbsent, layeredfs.EntryRegular, layeredfs.EntryDirectory, layeredfs.EntrySymlink}
	wanted := map[layeredfs.QualifiedPath]layeredfs.EntryKind{}
	manifest := checkpoint.Manifest{CheckpointID: "cp-kinds", WorkerID: "worker-kinds"}
	body := []byte("worker\n")
	sha, _, err := fx.cpStore.WriteBlobBytes(body)
	testutil.FailErr(t, "store the worker's file", err)
	for _, held := range kinds {
		for _, want := range kinds {
			rel := string(held) + "-to-" + string(want)
			onDisk := filepath.Join(fx.trunkDir, rel)
			switch held {
			case layeredfs.EntryAbsent, layeredfs.EntryFIFO, layeredfs.EntrySocket:
			case layeredfs.EntryRegular:
				writeFile(t, onDisk, "project\n")
			case layeredfs.EntryDirectory:
				writeFile(t, filepath.Join(onDisk, "nested", "file.txt"), "project\n")
			case layeredfs.EntrySymlink:
				testutil.FailErr(t, "link "+rel, os.Symlink("app.go", onDisk))
			}
			path := layeredfs.QualifiedPath{RootID: "primary", Rel: rel}
			wanted[path] = want
			entry := checkpoint.ManifestEntry{
				Path: path, Kind: want, Deleted: want == layeredfs.EntryAbsent,
				Base: layeredfs.BaseCapture{Path: path, Kind: layeredfs.EntryAbsent},
			}
			switch want {
			case layeredfs.EntryAbsent, layeredfs.EntryFIFO, layeredfs.EntrySocket:
			case layeredfs.EntryRegular:
				entry.Final = layeredfs.ChangeFinalAttr{Mode: 0o644, SHA256: sha, Size: int64(len(body))}
			case layeredfs.EntryDirectory:
				entry.Final.Mode = 0o755
			case layeredfs.EntrySymlink:
				entry.Final.LinkTarget = "keep.txt"
			}
			manifest.Entries = append(manifest.Entries, entry)
		}
	}

	for name, prepare := range map[string]adapter.Adapter{"mounted": fx.mountedAdp, "copied": adapter.NewEagerCopyAdapter()} {
		t.Run(name, func(t *testing.T) {
			view, err := prepare.Prepare(t.Context(), fx.prepareRequest("view-kinds-"+name))
			testutil.FailErr(t, "prepare", err)
			defer func() { _, _ = prepare.Release(context.Background(), view.ViewID) }()
			testutil.FailErr(t, "restore", fx.coord.ApplyCheckpointToView(t.Context(), view, manifest))
			for path, want := range wanted {
				if got := coreKind(t, view.Core, path); got != want {
					t.Errorf("%s: view holds %s", path.Rel, got)
				}
				if view.Facts.PreparationKind == adapter.PreparationMaterialized {
					if got := diskKind(t, filepath.Join(view.Roots[0].WorkspacePath, path.Rel)); got != want {
						t.Errorf("%s: disk holds %s", path.Rel, got)
					}
				}
			}
		})
	}
}

func coreKind(t *testing.T, core *layeredfs.Core, path layeredfs.QualifiedPath) layeredfs.EntryKind {
	t.Helper()
	attr, err := core.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return layeredfs.EntryAbsent
	}
	testutil.FailErr(t, "read "+path.Rel, err)
	return attr.Kind
}

func diskKind(t *testing.T, path string) layeredfs.EntryKind {
	t.Helper()
	info, err := os.Lstat(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return layeredfs.EntryAbsent
	case err != nil:
		testutil.FailErr(t, "read "+path, err)
	case info.IsDir():
		return layeredfs.EntryDirectory
	case info.Mode()&fs.ModeSymlink != 0:
		return layeredfs.EntrySymlink
	}
	return layeredfs.EntryRegular
}
