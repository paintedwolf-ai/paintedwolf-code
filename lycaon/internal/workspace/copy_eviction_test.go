//go:build darwin || linux

package workspace

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestEvictionAccountsForThePreparedCopy(t *testing.T) {
	for _, change := range []string{"added directory", "removed directory", "attribute", "hard link", "foreign preparation"} {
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
			_, err = PublishBranchCheckpoint(ctx, root)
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
			default:
				name := "empty"
				if change == "foreign preparation" {
					name = "additional"
				}
				if _, err := os.Lstat(filepath.Join(root, name)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("deleted %s: %v", name, err)
				}
			}
			testutil.FailErr(t, "disconnect retained copy", mgr.SettleBranchRuntime(ctx, root, nil))
		})
	}
}
