//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

func TestReleaseCachedParentsRespectsPathBoundariesAndReopen(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "store")
	nested := filepath.Join(root, "projects", "p1")
	sibling := filepath.Join(base, "store-other")
	for _, dir := range []string{root, nested, sibling} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	}
	t.Cleanup(func() {
		ReleaseCachedParents(root)
		ReleaseCachedParents(sibling)
	})

	// Populate cache with sibling prefix root and verify ReleaseCachedParents(root) leaves it intact.
	sibParent, err := openParent(Location{Root: sibling, Rel: "sub/file.txt"}, true, 0o755)
	testutil.FailErr(t, "open sibling parent", err)
	sibFD := sibParent.fd
	sibParent.close()

	ReleaseCachedParents(root)

	sharedParentCache.mu.RLock()
	cached := sharedParentCache.dir
	sharedParentCache.mu.RUnlock()
	if cached == nil || cached.fd != sibFD {
		t.Fatal("sibling prefix cached parent was unexpectedly evicted")
	}
	var st unix.Stat_t
	if err := unix.Fstat(sibFD, &st); err != nil {
		t.Fatalf("sibling cached parent fd unexpectedly closed: %v", err)
	}

	// Populate cache with a nested directory beneath root and verify release closes it.
	nestedParent, err := openParent(Location{Root: nested, Rel: "model-content/ab/blob"}, true, 0o755)
	testutil.FailErr(t, "open nested parent", err)
	nestedFD := nestedParent.fd
	nestedParent.close()

	ReleaseCachedParents(root)

	sharedParentCache.mu.RLock()
	afterRelease := sharedParentCache.dir
	sharedParentCache.mu.RUnlock()
	if afterRelease != nil {
		t.Fatal("cached parent under root was not cleared")
	}
	if err := unix.Fstat(nestedFD, &st); !errors.Is(err, unix.EBADF) {
		t.Fatalf("released nested cached fd fstat err = %v, want EBADF", err)
	}

	// Repeated reopen beneath the same root succeeds and repopulates the cache cleanly.
	reopened, err := openParent(Location{Root: nested, Rel: "model-content/ab/blob"}, true, 0o755)
	testutil.FailErr(t, "reopen nested parent", err)
	if err := unix.Fstat(reopened.fd, &st); err != nil {
		reopened.close()
		t.Fatalf("reopened parent fd invalid: %v", err)
	}
	reopened.close()
}

func TestReleaseCachedParentsPreservesConcurrentCallerRef(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "store")
	nested := filepath.Join(root, "projects", "p1")
	testutil.FailErr(t, "mkdir", os.MkdirAll(nested, 0o755))
	t.Cleanup(func() { ReleaseCachedParents(root) })

	held, err := openParent(Location{Root: nested, Rel: "model-content/cd/blob"}, true, 0o755)
	testutil.FailErr(t, "open held parent", err)
	heldFD := held.fd

	// Dropping cache reference while caller holds openedParent must keep caller's FD valid.
	ReleaseCachedParents(root)

	sharedParentCache.mu.RLock()
	cached := sharedParentCache.dir
	sharedParentCache.mu.RUnlock()
	if cached != nil {
		held.close()
		t.Fatal("cache slot was not cleared")
	}
	var st unix.Stat_t
	if err := unix.Fstat(heldFD, &st); err != nil {
		held.close()
		t.Fatalf("caller fd closed while still held: %v", err)
	}

	// Once caller closes its own reference, the descriptor closes.
	held.close()
	if err := unix.Fstat(heldFD, &st); !errors.Is(err, unix.EBADF) {
		t.Fatalf("caller fd after close fstat err = %v, want EBADF", err)
	}
}
