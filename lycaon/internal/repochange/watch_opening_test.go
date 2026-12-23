package repochange

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

// The opening resync covers every earlier change, however late the platform
// reports it. Any change since the opening moves the source epoch.
func TestOnlyChangesSinceTheOpeningMoveTheEpoch(t *testing.T) {
	root := canonicalDir(t.TempDir())
	at := func(name string) string { return filepath.Join(root, name) }
	write := func(name string) error { return os.WriteFile(at(name), []byte(name), 0o600) }
	changes := map[string]struct {
		change func() error
		report string
		op     fsnotify.Op
	}{
		"write":           {func() error { return write("written") }, "written", fsnotify.Write},
		"permission":      {func() error { return os.Chmod(at("mode"), 0o644) }, "mode", fsnotify.Chmod},
		"replacement":     {func() error { return os.Rename(at("next"), at("replaced")) }, "replaced", fsnotify.Rename},
		"renamed folder":  {func() error { return os.Rename(at("folder"), at("moved")) }, "moved", fsnotify.Rename},
		"removal":         {func() error { return os.Remove(at("removed")) }, "removed", fsnotify.Create | fsnotify.Remove},
		"nested checkout": {func() error { return write("module/.git") }, "module/.git", fsnotify.Create | fsnotify.Write},
	}
	for _, folder := range []string{"folder", "module"} {
		testutil.FailErr(t, "create "+folder, os.Mkdir(at(folder), 0o755))
	}
	earlier := []string{"written", "mode", "replaced", "next", "removed", "module/.git"}
	for _, name := range earlier {
		testutil.FailErr(t, "write "+name, write(name))
	}
	earlier = append(earlier, "folder", "module")
	testutil.WaitFor(t, "the clock passes the fixture's last change", func() bool {
		opening := openingAt(root)
		for _, name := range earlier {
			if !opening.covers(at(name)) {
				return false
			}
		}
		return true
	})

	platform := &errorTestWatcher{events: make(chan fsnotify.Event), errors: make(chan error), resync: make(chan struct{})}
	factory := func(string) PlatformWatcher { return platform }
	WatcherFactoryForTest.Store(&factory)
	t.Cleanup(func() { WatcherFactoryForTest.Store(nil) })
	registry := newWatcherRegistry()
	t.Cleanup(registry.CloseAll)
	registry.Ensure(t.Context(), root)
	watcher := registry.byDir[root]

	opened := CurrentEpoch(root)
	for _, name := range earlier {
		watcher.handleWatcherEvent(t.Context(), fsnotify.Event{Name: at(name), Op: fsnotify.Create | fsnotify.Write})
	}
	if now := CurrentEpoch(root); now != opened {
		t.Errorf("reports of earlier changes moved the epoch from %+v to %+v", opened, now)
	}
	for name, tc := range changes {
		before := CurrentEpoch(root)
		testutil.FailErr(t, name, tc.change())
		watcher.handleWatcherEvent(t.Context(), fsnotify.Event{Name: at(tc.report), Op: tc.op})
		if CurrentEpoch(root) == before {
			t.Errorf("%s after the opening left the epoch at %+v", name, before)
		}
	}
}
