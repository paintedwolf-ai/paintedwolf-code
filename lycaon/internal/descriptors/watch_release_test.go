package descriptors_test

import (
	"fmt"
	"os"
	"path/filepath"

	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

// Closing a watcher returns its descriptors to the operating system, not only to
// the budget. This guards fsnotify's kqueue Close, which can leak every watch
// descriptor (fsnotify #732).
func TestClosingWatcherReleasesDescriptors(t *testing.T) {
	if descriptors.DirectoryCost(2) == descriptors.DirectoryCost(1) {
		t.Skip("watch costs one unit per directory: no per-entry descriptors to leak")
	}

	root := t.TempDir()
	for d := range 4 {
		dir := filepath.Join(root, fmt.Sprintf("d%d", d))
		testutil.FailErr(t, "mkdir tree dir", os.Mkdir(dir, 0o755))
		for f := range 32 {
			name := filepath.Join(dir, fmt.Sprintf("f%02d", f))
			testutil.FailErr(t, "write tree file", os.WriteFile(name, []byte("x"), 0o644))
		}
	}

	before := resourceguard.DescriptorCount(t)

	fw, err := fsnotify.NewWatcher()
	testutil.FailErr(t, "new watcher", err)
	testutil.FailErr(t, "watch root", fw.Add(root))
	for d := range 4 {
		testutil.FailErr(t, "watch dir", fw.Add(filepath.Join(root, fmt.Sprintf("d%d", d))))
	}

	held := resourceguard.DescriptorCount(t)
	if held <= before {
		t.Skipf("watching opened no descriptors on this platform (%d -> %d)", before, held)
	}

	testutil.FailErr(t, "close watcher", fw.Close())

	if after := resourceguard.DescriptorCount(t); after > before {
		t.Fatalf("descriptors after close = %d, was %d before watching (peaked at %d): "+
			"a closed watcher still holds %d files, so watching a repository leaks the "+
			"engine's file handles", after, before, held, after-before)
	}
}
