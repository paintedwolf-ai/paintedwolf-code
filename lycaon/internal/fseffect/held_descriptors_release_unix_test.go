//go:build darwin || linux

package fseffect

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fssync"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReleaseCachedParentsRespectsPathBoundariesAndReopen(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "store")
	nested := filepath.Join(root, "projects", "p1")
	sibling := filepath.Join(base, "store-other")
	trailingSpace := filepath.Join(base, "store ")
	for _, dir := range []string{root, nested, sibling, trailingSpace} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(dir, 0o755))
	}
	link := filepath.Join(base, "store-link")
	testutil.FailErr(t, "symlink", os.Symlink(root, link))
	t.Cleanup(func() {
		ReleaseCachedParents(root)
		ReleaseCachedParents(sibling)
		ReleaseCachedParents(trailingSpace)
	})

	// Sibling prefix and whitespace-distinct roots must not be evicted by ReleaseCachedParents(root).
	for _, protected := range []string{sibling, trailingSpace} {
		parent, err := openParent(Location{Root: protected, Rel: "sub/file.txt"}, makeParent, 0o755)
		testutil.FailErr(t, "open protected parent", err)
		protectedFD := parent.fd
		parent.close()

		ReleaseCachedParents(root)

		sharedParentCache.mu.RLock()
		cached := sharedParentCache.dir
		sharedParentCache.mu.RUnlock()
		if cached == nil || cached.fd != protectedFD {
			t.Fatalf("protected root %q cached parent was unexpectedly evicted", protected)
		}
		var st unix.Stat_t
		if err := unix.Fstat(protectedFD, &st); err != nil {
			t.Fatalf("protected root %q cached parent fd unexpectedly closed: %v", protected, err)
		}
	}

	// Populate cache with a nested directory beneath root and release through symlink alias.
	nestedParent, err := openParent(Location{Root: nested, Rel: "model-content/ab/blob"}, makeParent, 0o755)
	testutil.FailErr(t, "open nested parent", err)
	nestedFD := nestedParent.fd
	nestedParent.close()

	ReleaseCachedParents(link)

	sharedParentCache.mu.RLock()
	afterRelease := sharedParentCache.dir
	sharedParentCache.mu.RUnlock()
	if afterRelease != nil {
		t.Fatal("cached parent under root was not cleared via symlink alias")
	}
	var st unix.Stat_t
	if err := unix.Fstat(nestedFD, &st); !errors.Is(err, unix.EBADF) {
		t.Fatalf("released nested cached fd fstat err = %v, want EBADF", err)
	}

	// Repeated reopen beneath the same root succeeds and repopulates the cache cleanly.
	reopened, err := openParent(Location{Root: nested, Rel: "model-content/ab/blob"}, makeParent, 0o755)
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

	held, err := openParent(Location{Root: nested, Rel: "model-content/cd/blob"}, makeParent, 0o755)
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

func TestReplacementVerifiesBytesWithoutDirectoryReadPermission(t *testing.T) {
	root := t.TempDir()
	folder := filepath.Join(root, "traversable")
	testutil.FailErr(t, "mkdir parent", os.Mkdir(folder, 0o311))
	t.Cleanup(func() { _ = os.Chmod(folder, 0o755) })
	// Some systems permit syncing the search descriptor itself. Check the
	// filesystem directly, independently of replacement and its sync fallback.
	fd, err := unix.Open(folder, metadataOpenFlags(true)|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	testutil.FailErr(t, "open for traversal", err)
	syncErr := fssync.FD(fd)
	testutil.FailErr(t, "close traversal descriptor", unix.Close(fd))
	want := PublicationDurable
	if errors.Is(syncErr, unix.EBADF) {
		if _, err := os.ReadDir(folder); errors.Is(err, os.ErrPermission) {
			want = PublicationReplaced
		} else {
			testutil.FailErr(t, "read directory", err)
		}
	} else {
		testutil.FailErr(t, "sync traversal descriptor", syncErr)
	}
	t.Logf("directory sync with traversal descriptor = %v, expected publication %v", syncErr, want)
	target := filepath.Join(folder, "written")
	for _, corrupt := range []bool{false, true} {
		result, err := replace(ReplaceRequest{
			Location: Location{Root: root, Rel: "traversable/written"},
			Source:   strings.NewReader("before"),
			Mode:     0o600,
		}, func(at stage) error {
			if corrupt && at == stageRenamed {
				return os.WriteFile(target, []byte("edited"), 0o600)
			}
			return nil
		})
		if corrupt {
			if !errors.Is(err, ErrPostcondition) || result.Verified {
				t.Fatalf("edited destination gave %+v, %v", result, err)
			}
		} else {
			testutil.FailErr(t, "replace without listing", err)
			got, readErr := os.ReadFile(target)
			testutil.FailErr(t, "read published bytes", readErr)
			if !result.Verified || string(got) != "before" {
				t.Fatalf("replacement gave %+v and %q", result, got)
			}
		}
		if result.Publication != want {
			t.Fatalf("publication in search-only parent = %v, want %v", result.Publication, want)
		}
	}
}
