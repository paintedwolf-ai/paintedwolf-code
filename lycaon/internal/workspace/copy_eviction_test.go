//go:build darwin || linux

package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestEvictionAccountsForThePreparedCopy(t *testing.T) {
	for _, change := range []string{"added directory", "removed directory", "attribute", "hard link", "foreign preparation", "distinct names", "unregistered Git directory"} {
		t.Run(change, func(t *testing.T) {
			ctx, source := t.Context(), materializedSource(t)
			mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
			before, err := mgr.CreateWorkerWorkspace(ctx, source, "before")
			testutil.FailErr(t, "prepare earlier copy", err)
			other, err := os.ReadFile(enginepaths.StatManifestForBranchRoot(before.Root))
			testutil.FailErr(t, "read earlier preparation", err)
			testutil.FailErr(t, "release earlier copy", mgr.DestroyWorkerWorkspace(ctx, before))

			testutil.FailErr(t, "add file", os.WriteFile(filepath.Join(source, "additional"), []byte("new"), 0o644))
			testutil.FailErr(t, "add folder", os.Mkdir(filepath.Join(source, "empty"), 0o755))
			current, err := mgr.CreateWorkerWorkspace(ctx, source, "after")
			testutil.FailErr(t, "prepare copy", err)
			root := current.Root
			file := filepath.Join(root, "main.go")
			testutil.FailErr(t, "edit", os.WriteFile(file, []byte("package saved\n"), 0o644))
			if change == "distinct names" {
				testutil.FailErr(t, "add published name", os.WriteFile(filepath.Join(root, "z"), []byte("saved"), 0o644))
			}
			_, err = PublishBranchCheckpoint(ctx, mgr.stateRoot, root)
			testutil.FailErr(t, "publish", err)
			switch change {
			case "added directory":
				testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, "new"), 0o755))
			case "removed directory":
				testutil.FailErr(t, "remove folder", os.Remove(filepath.Join(root, "empty")))
			case "attribute":
				testutil.FailErr(t, "set attribute", unix.Lsetxattr(file, "user.worker", []byte("late"), 0))
			case "hard link":
				testutil.FailErr(t, "create link", os.Link(file, filepath.Join(root, "alias")))
			case "distinct names":
				testutil.FailErr(t, "add distinct name", os.WriteFile(filepath.Join(root, " z"), []byte("unpublished"), 0o644))
			case "unregistered Git directory":
				testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, ".git"), 0o755))
			case "foreign preparation":
				testutil.FailErr(t, "remove file", os.Remove(filepath.Join(root, "additional")))
				testutil.FailErr(t, "replace preparation", os.WriteFile(enginepaths.StatManifestForBranchRoot(root), other, 0o600))
			}
			err = mgr.EvictWorkerBranch(ctx, root, nil)
			if err == nil {
				t.Fatal("evicted a copy with an unpublished change")
			}
			if body, readErr := os.ReadFile(file); readErr != nil || string(body) != "package saved\n" {
				t.Fatalf("lost copy after refusal %v: %q, %v", err, body, readErr)
			}
			switch change {
			case "added directory":
				if info, err := os.Stat(filepath.Join(root, "new")); err != nil || !info.IsDir() {
					t.Fatalf("added folder: %v, %v", info, err)
				}
			case "attribute":
				value := make([]byte, 8)
				n, err := unix.Lgetxattr(file, "user.worker", value)
				if err != nil || string(value[:n]) != "late" {
					t.Fatalf("attribute: %q, %v", value, err)
				}
			case "hard link":
				alias, err := os.Stat(filepath.Join(root, "alias"))
				testutil.FailErr(t, "read link", err)
				original, err := os.Stat(file)
				if err != nil || !os.SameFile(original, alias) {
					t.Fatalf("lost hard link: %v", err)
				}
			case "distinct names":
				raw, err := os.ReadFile(filepath.Join(root, " z"))
				if err != nil || string(raw) != "unpublished" {
					t.Fatalf("distinct name: %q, %v", raw, err)
				}
			case "unregistered Git directory":
				if info, err := os.Stat(filepath.Join(root, ".git")); err != nil || !info.IsDir() {
					t.Fatalf("Git folder: %v, %v", info, err)
				}
			default:
				name := "empty"
				if change == "foreign preparation" {
					name = "additional"
				}
				if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deleted %s: %v", name, err)
				}
			}
			testutil.FailErr(t, "disconnect retained copy", mgr.SettleBranchRuntime(ctx, root, nil).Report())
		})
	}

	t.Run("evicts clean published copy", func(t *testing.T) {
		ctx, source := t.Context(), materializedSource(t)
		mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
		current, err := mgr.CreateWorkerWorkspace(ctx, source, "clean")
		testutil.FailErr(t, "prepare copy", err)
		file := filepath.Join(current.Root, "main.go")
		testutil.FailErr(t, "edit", os.WriteFile(file, []byte("package saved\n"), 0o644))
		_, err = PublishBranchCheckpoint(ctx, mgr.stateRoot, current.Root)
		testutil.FailErr(t, "publish", err)
		testutil.FailErr(t, "evict clean published copy", mgr.EvictWorkerBranch(ctx, current.Root, nil))
		if _, statErr := os.Stat(current.Root); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected evicted copy root removed, got err=%v", statErr)
		}
	})
}

func TestReleasePreservesTreeUntilItCanBeRemoved(t *testing.T) {
	for _, change := range []string{"mode", "distinct names", "unregistered repository", "unchanged"} {
		t.Run(change, func(t *testing.T) {
			ctx, source := t.Context(), materializedSource(t)
			mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
			if change == "unchanged" {
				testutil.FailErr(t, "set source mode", os.Chmod(filepath.Join(source, "kept"), 0o555))
				t.Cleanup(func() { _ = os.Chmod(filepath.Join(source, "kept"), 0o755) })
			}
			b, err := mgr.CreateWorkerWorkspace(ctx, source, "copy")
			testutil.FailErr(t, "prepare copy", err)
			dir := filepath.Join(b.Root, "kept")
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
			switch change {
			case "unchanged":
				testutil.FailErr(t, "disconnect protected copy", mgr.SettleBranchRuntime(ctx, b.Root, nil).Report())
				if _, err := LoadBranchLayout(b.Root); err != nil {
					t.Fatalf("reopen protected copy: %v", err)
				}
				if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o555 {
					t.Fatalf("settlement changed protected directory: %v %v", info, err)
				}
			case "unregistered repository":
				testutil.FailErr(t, "create repository", os.Mkdir(filepath.Join(b.Root, ".git"), 0o700))
			case "mode":
				testutil.FailErr(t, "remove write access", os.Chmod(dir, 0o555))
			case "distinct names":
				for _, root := range []string{b.Root, source} {
					testutil.FailErr(t, "save z", os.WriteFile(filepath.Join(root, "z"), []byte("saved"), 0o644))
				}
				testutil.FailErr(t, "add distinct name", os.WriteFile(filepath.Join(b.Root, " z"), []byte("unpublished"), 0o644))
			}
			err = mgr.DestroyWorkerWorkspace(ctx, b)
			if change == "unchanged" {
				testutil.FailErr(t, "release unmodified copy", err)
				if _, err := os.Lstat(b.Root); !os.IsNotExist(err) {
					t.Fatalf("clean copy remained: %v", err)
				}
				return
			}
			if change == "unregistered repository" {
				if info, e := os.Stat(filepath.Join(b.Root, ".git")); e != nil || !info.IsDir() {
					t.Fatalf("release %v removed repository: %v", err, e)
				}
			} else if change == "mode" {
				if info, statErr := os.Stat(dir); statErr != nil || info.Mode().Perm() != 0o555 {
					t.Fatalf("release %v changed the protected directory: %v %v", err, info, statErr)
				}
			} else if body, readErr := os.ReadFile(filepath.Join(b.Root, " z")); readErr != nil || string(body) != "unpublished" {
				t.Fatalf("release %v lost a distinct file: %q %v", err, body, readErr)
			}
			if !errors.Is(err, ErrBranchRetained) {
				t.Fatalf("release with an unsaved change: %v", err)
			}
		})
	}
}

func TestReleaseRequiresEveryEntryInAPreparedRoot(t *testing.T) {
	for _, extra := range []string{"", "unknown", ".git"} {
		t.Run("extra="+extra, func(t *testing.T) {
			ctx := t.Context()
			mgr := newMaterializedManager(t, t.TempDir(), platform.NewSelector(platform.Config{}), nil)
			roots := []projectroot.RootRef{
				{ID: "p", Label: "one", Path: materializedSource(t), IsPrimary: true},
				{ID: "s", Label: "two", Path: materializedSource(t)},
			}
			b, _, err := mgr.CreateWorkerBranch(ctx, roots, "p", "job")
			testutil.FailErr(t, "prepare roots", err)
			if extra != "" {
				testutil.FailErr(t, "add folder outside roots", os.Mkdir(filepath.Join(b.Root, extra), 0o700))
			}
			err = mgr.DestroyWorkerWorkspace(ctx, b)
			if extra == "" {
				testutil.FailErr(t, "release mapped roots", err)
				if _, e := os.Stat(b.Root); !os.IsNotExist(e) {
					t.Fatalf("mapped roots remain: %v", e)
				}
			} else if info, e := os.Stat(filepath.Join(b.Root, extra)); !errors.Is(err, ErrBranchRetained) || e != nil || !info.IsDir() {
				t.Fatalf("unmapped directory after release: %v, %v", err, e)
			}
		})
	}
}

// Start recovery after the old tree has gone but before the journal
// and the preparation files have been retired.
func preparePreviouslyEvictedCopy(t *testing.T, mgr *Manager, root string) {
	t.Helper()
	testutil.FailErr(t, "disconnect copy", mgr.SettleBranchRuntime(t.Context(), root, nil).Report())
	dir := enginepaths.MetaDirForBranchRoot(root)
	meta, err := LoadJobMeta(dir)
	testutil.FailErr(t, "read copy", err)
	id, err := fspath.EntryIdentity(root)
	testutil.FailErr(t, "read identity", err)
	meta.markSettled()
	meta.Release = &folderRelease{Identity: id, Digest: "previously-verified"}
	testutil.FailErr(t, "record interrupted eviction", WriteJobMeta(dir, meta))
	testutil.FailErr(t, "remove fixture tree", os.RemoveAll(root))
}

func assertPublishedCopyKept(t *testing.T, mgr *Manager, binding *Binding) {
	t.Helper()
	_, before, ok := BranchCheckpoint(binding.Root)
	if !ok || before == "" {
		t.Fatal("missing publication before release")
	}
	if err := mgr.DestroyWorkerWorkspace(t.Context(), binding); !errors.Is(err, errPublishedCopy) {
		t.Fatalf("release published copy: %v", err)
	}
	if _, after, ok := BranchCheckpoint(binding.Root); !ok || after != before || !BranchTreePresent(binding.Root) {
		t.Fatalf("lost copy or checkpoint %q after release: %q", before, after)
	}
}
