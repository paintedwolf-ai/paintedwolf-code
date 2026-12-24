package hostcontracts

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A watch is kept by path. A path that no project stores any more is not
// watched, even though its folder is attached by another path.
func TestDetachedPathGivesUpItsOwnWatch(t *testing.T) {
	f := newMovedFolder(t)
	second := f.create(t, "second", f.path)
	watched := func(path string) bool {
		repochange.EnsureRoot(t.Context(), path)
		return repochange.Coverage(path).Watching
	}
	if !watched(f.oldPath) || !watched(f.path) {
		t.Fatal("an attached path is not watched")
	}
	f.detach(t, f.first, f.oldPath)
	if watched(f.oldPath) || !watched(f.path) {
		t.Fatalf("after the first detach: detached path watched %v, attached path watched %v", watched(f.oldPath), watched(f.path))
	}
	f.detach(t, second, f.path)
	if watched(f.path) {
		t.Fatal("the last path kept its watch")
	}
}

// The catalog also opens folders that no project attaches, such as a linked
// worktree. An attached root that cannot be read does not stop it.
func TestCatalogOpensALinkedWorktreeBesideAnUnreadableRoot(t *testing.T) {
	f := newMovedFolder(t)
	parent := filepath.Dir(f.oldPath)
	t.Cleanup(func() { testutil.FailErr(t, "allow reading", os.Chmod(parent, 0o700)) }) //nolint:gosec // A folder needs its search bit.
	testutil.FailErr(t, "deny reading", os.Chmod(parent, 0))
	root := sourcecatalog.Root{ID: "linked", Path: t.TempDir()}
	testutil.FailErr(t, "catalog linked worktree", sourcecatalog.Process().Directories.WarmNavigation(t.Context(), f.first.ID, root))
}
