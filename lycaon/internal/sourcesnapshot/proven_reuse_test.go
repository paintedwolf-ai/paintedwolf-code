package sourcesnapshot

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// filesRead reports which files a call opened to hash them.
func filesRead(t *testing.T, store *Store, root string, call func()) []string {
	t.Helper()
	var mu sync.Mutex
	var read []string
	store.onCapture = func(abs string) {
		rel, err := filepath.Rel(root, abs)
		testutil.FailErr(t, "name read file", err)
		mu.Lock()
		read = append(read, filepath.ToSlash(rel))
		mu.Unlock()
	}
	defer func() { store.onCapture = nil }()
	call()
	slices.Sort(read)
	return slices.Compact(read)
}

// Where the watcher cannot prove delivery, each file proves itself: a capture
// hashes the files that may have changed and no others.
func TestUnprovenCaptureReadsOnlyFilesThatMayHaveChanged(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	names := []string{"edited.go", "kept.go", "left.go", "replaced.go", "right.go"}
	for _, name := range names {
		writeSource(t, root, name, "package "+name[:4]+" // v1\n")
	}
	stamp := time.Now().Add(-time.Hour)
	for _, name := range names {
		testutil.FailErr(t, "set time", os.Chtimes(filepath.Join(root, name), stamp, stamp))
	}
	coverRoot(t, root)
	store.watcher.settle = func(context.Context, string, time.Duration) repochange.SettleStatus {
		return repochange.SettleUnproven
	}
	capture := func(verify Verify) []string {
		repochangetest.Settle(t, root)
		return filesRead(t, store, root, func() {
			snap, err := store.Ensure(t.Context(), Request{Roots: []Root{{Path: root}}, Verify: verify})
			testutil.FailErr(t, "capture", err)
			got, want := snapshotContentHashes(t, store, snap), diskContentHashes(t, root)
			if snap.Quality != CaptureExact || len(got) != len(want) {
				t.Fatalf("capture = %q with %d files, want exact with %d", snap.Quality, len(got), len(want))
			}
			for path, digest := range want {
				if got[path] != digest {
					t.Errorf("%s = %s, want what is on disk, %s", path, got[path], digest)
				}
			}
		})
	}
	expect := func(when string, got, want []string) {
		t.Helper()
		if !slices.Equal(got, want) {
			t.Fatalf("%s read %v, want %v", when, got, want)
		}
	}
	expect("the first capture", capture(VerifyStat), names)
	expect("a capture without a change", capture(VerifyStat), nil)
	expect("a content capture without a change", capture(VerifyContent), nil)
	expect("a capture that must read again", capture(VerifyReread), names)

	// Every change below keeps the size and the modification time.
	at := func(name string) string { return filepath.Join(root, name) }
	writeSource(t, root, "edited.go", "package edit // v2\n")
	testutil.FailErr(t, "restore time", os.Chtimes(at("edited.go"), stamp, stamp))
	outside := t.TempDir()
	writeSource(t, outside, "new.go", "package repl // v2\n")
	testutil.FailErr(t, "set replacement time", os.Chtimes(filepath.Join(outside, "new.go"), stamp, stamp))
	testutil.FailErr(t, "replace", os.Rename(filepath.Join(outside, "new.go"), at("replaced.go")))
	testutil.FailErr(t, "swap out", os.Rename(at("left.go"), at("held.go")))
	testutil.FailErr(t, "swap", os.Rename(at("right.go"), at("left.go")))
	testutil.FailErr(t, "swap in", os.Rename(at("held.go"), at("right.go")))
	expect("a capture after hidden changes", capture(VerifyStat), []string{"edited.go", "left.go", "replaced.go", "right.go"})
	expect("a capture after that", capture(VerifyStat), nil)
}
