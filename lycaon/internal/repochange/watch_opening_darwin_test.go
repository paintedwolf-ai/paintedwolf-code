//go:build darwin && cgo

package repochange

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsevents"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

// unchangedSinceOpening returns a file and an opening taken after its last change.
func unchangedSinceOpening(t *testing.T) (string, watchOpening) {
	t.Helper()
	root, err := resolveWatchPath(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	path := filepath.Join(root, "unchanged")
	testutil.FailErr(t, "write unchanged file", os.WriteFile(path, nil, 0o600))
	return path, openingCovering(t, root, path)
}

func openingCovering(t *testing.T, root string, paths ...string) watchOpening {
	t.Helper()
	var opening watchOpening
	testutil.WaitFor(t, "the clock passes the last change", func() bool {
		opening = openingAt(root)
		for _, path := range paths {
			if !opening.covers(path) {
				return false
			}
		}
		return true
	})
	return opening
}

// The opening resync covers every earlier change, however late macOS reports
// it. A report of any change since is delivered.
func TestOnlyReportsOfChangesSinceTheOpeningAreDelivered(t *testing.T) {
	root, err := resolveWatchPath(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	at := func(name string) string { return filepath.Join(root, name) }
	var earlier []string
	for _, folder := range []string{"renamed-folder", "cloned-folder"} {
		testutil.FailErr(t, "create "+folder, os.Mkdir(at(folder), 0o755))
		earlier = append(earlier, at(folder))
	}
	for _, file := range []string{"written", "stored", "mode", "replaced", "next", "linked", "removed"} {
		testutil.FailErr(t, "write "+file, os.WriteFile(at(file), []byte(file), 0o600))
		earlier = append(earlier, at(file))
	}
	stored, err := os.OpenFile(at("stored"), os.O_RDWR, 0)
	testutil.FailErr(t, "open the mapped file", err)
	t.Cleanup(func() { _ = stored.Close() })
	mapping, err := unix.Mmap(int(stored.Fd()), 0, len("stored"), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	testutil.FailErr(t, "map the file", err)
	t.Cleanup(func() { _ = unix.Munmap(mapping) })

	w := newBatchWatcher()
	w.opening = openingCovering(t, root, earlier...)
	report := func(path string, flags fsevents.EventFlags) bool {
		w.enqueueBatch([]fsevents.Event{{Path: path, Flags: flags}})
		_, delivered := w.nextDelivery()
		return delivered
	}
	for _, path := range earlier {
		if report(path, fsevents.ItemCreated|fsevents.ItemRenamed|fsevents.ItemModified) {
			t.Errorf("a report of %s as it was at the opening was delivered", filepath.Base(path))
		}
	}

	clock := w.opening.clock
	for name, set := range map[string]int64{"back": -3600, "forward": 3600} {
		w.opening.clock.Sec = clock.Sec - set
		if !report(at("written"), fsevents.ItemModified) {
			t.Errorf("a report was ignored after the clock was set %s", name)
		}
	}
	w.opening.clock = clock

	for name, tc := range map[string]struct {
		change func() error
		path   string
		flags  fsevents.EventFlags
	}{
		"write":           {func() error { return os.WriteFile(at("written"), []byte("again"), 0o600) }, "written", fsevents.ItemModified},
		"earlier mapping": {func() error { mapping[0]++; return unix.Msync(mapping, unix.MS_SYNC) }, "stored", fsevents.ItemModified},
		"permission":      {func() error { return os.Chmod(at("mode"), 0o644) }, "mode", fsevents.ItemInodeMetaMod},
		"replacement":     {func() error { return os.Rename(at("next"), at("replaced")) }, "replaced", fsevents.ItemRenamed},
		"renamed folder":  {func() error { return os.Rename(at("renamed-folder"), at("moved")) }, "moved", fsevents.ItemRenamed},
		"cloned folder":   {func() error { return unix.Clonefile(at("cloned-folder"), at("clone"), 0) }, "clone", fsevents.ItemCreated},
		"second name":     {func() error { return os.Link(at("linked"), at("link")) }, "link", fsevents.ItemCreated},
		"removal":         {func() error { return os.Remove(at("removed")) }, "removed", fsevents.ItemCreated | fsevents.ItemRemoved},
	} {
		testutil.FailErr(t, name, tc.change())
		if !report(at(tc.path), tc.flags) {
			t.Errorf("a report of a %s since the opening was ignored", name)
		}
	}
}
