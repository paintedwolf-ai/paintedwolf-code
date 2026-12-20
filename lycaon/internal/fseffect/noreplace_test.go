package fseffect_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReplaceNoReplaceAndRequireExistingParent(t *testing.T) {
	root := t.TempDir()

	// Missing parent must be refused without creating the directory.
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location:              fseffect.Location{Root: root, Rel: filepath.Join("missing", "out.txt")},
		Source:                strings.NewReader("hello"),
		Mode:                  0o600,
		RequireExistingParent: true,
		NoReplace:             true,
	})
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing parent err = %v, want fs.ErrNotExist", err)
	}
	if _, statErr := os.Lstat(filepath.Join(root, "missing")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("missing parent was created unexpectedly: %v", statErr)
	}

	// Existing parent + unoccupied destination succeeds.
	sub := filepath.Join(root, "sub")
	testutil.FailErr(t, "mkdir sub", os.Mkdir(sub, 0o700))
	res, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location:              fseffect.Location{Root: root, Rel: filepath.Join("sub", "out.txt")},
		Source:                strings.NewReader("first"),
		Mode:                  0o600,
		RequireExistingParent: true,
		NoReplace:             true,
	})
	testutil.FailErr(t, "first no-replace write", err)
	if res.Bytes != 5 || !res.Publication.Committed() {
		t.Fatalf("unexpected first result: %+v", res)
	}

	// Second write to same destination must fail with fs.ErrExist and preserve "first".
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location:              fseffect.Location{Root: root, Rel: filepath.Join("sub", "out.txt")},
		Source:                strings.NewReader("second"),
		Mode:                  0o600,
		RequireExistingParent: true,
		NoReplace:             true,
	})
	if !errors.Is(err, fs.ErrExist) {
		t.Fatalf("second no-replace err = %v, want fs.ErrExist", err)
	}
	got, err := os.ReadFile(filepath.Join(sub, "out.txt"))
	testutil.FailErr(t, "read preserved file", err)
	if string(got) != "first" {
		t.Fatalf("destination clobbered: got %q, want %q", string(got), "first")
	}
}

func TestRelocateGuardedExistingParentConcurrentNoClobber(t *testing.T) {
	root := t.TempDir()
	stageDir := filepath.Join(root, ".stage")
	destDir := filepath.Join(root, "dest")
	testutil.FailErr(t, "mkdir stage", os.Mkdir(stageDir, 0o700))
	testutil.FailErr(t, "mkdir dest", os.Mkdir(destDir, 0o700))

	// Missing destination parent must fail without creating it.
	srcMissing := filepath.Join(".stage", "missing-parent.tmp")
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: root, Rel: srcMissing},
		Source:   strings.NewReader("x"),
		Mode:     0o600,
	})
	testutil.FailErr(t, "stage missing-parent file", err)
	idMissing, err := fspath.EntryIdentity(filepath.Join(root, srcMissing))
	testutil.FailErr(t, "identity missing-parent file", err)
	err = fseffect.RelocateGuardedExistingParent(
		fseffect.Location{Root: root, Rel: srcMissing},
		fseffect.Location{Root: root, Rel: filepath.Join("nope", "out.txt")},
		idMissing,
	)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("relocate to missing parent err = %v, want fs.ErrNotExist", err)
	}
	if _, statErr := os.Lstat(filepath.Join(root, "nope")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("missing parent dir was created: %v", statErr)
	}

	// Concurrent racers targeting the same destination: exactly one wins.
	const workers = 8
	var (
		wg       sync.WaitGroup
		start    = make(chan struct{})
		wins     atomic.Int32
		failures atomic.Int32
	)
	for i := range workers {
		rel := filepath.Join(".stage", "racer-"+string(rune('a'+i))+".tmp")
		_, err := fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.Location{Root: root, Rel: rel},
			Source:   strings.NewReader("payload-" + string(rune('a'+i))),
			Mode:     0o600,
		})
		testutil.FailErr(t, "stage racer", err)
		id, err := fspath.EntryIdentity(filepath.Join(root, rel))
		testutil.FailErr(t, "identity racer", err)

		wg.Add(1)
		go func(srcRel, expectedID string) {
			defer wg.Done()
			<-start
			relocErr := fseffect.RelocateGuardedExistingParent(
				fseffect.Location{Root: root, Rel: srcRel},
				fseffect.Location{Root: root, Rel: filepath.Join("dest", "winner.txt")},
				expectedID,
			)
			if relocErr == nil {
				wins.Add(1)
			} else if errors.Is(relocErr, fs.ErrExist) {
				failures.Add(1)
			} else {
				t.Errorf("unexpected relocate error: %v", relocErr)
			}
		}(rel, id)
	}
	close(start)
	wg.Wait()

	if wins.Load() != 1 || failures.Load() != workers-1 {
		t.Fatalf("concurrent wins=%d failures=%d, want 1 and %d", wins.Load(), failures.Load(), workers-1)
	}
}
