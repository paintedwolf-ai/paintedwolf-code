//go:build darwin || linux

package pathnotice

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

type heard struct {
	mu    sync.Mutex
	paths map[string]bool
}

func (h *heard) notify(path string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.paths == nil {
		h.paths = make(map[string]bool)
	}
	h.paths[path] = true
}

func (h *heard) await(t *testing.T, path string) {
	t.Helper()
	testutil.WaitFor(t, "a notice for "+filepath.Base(path), func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.paths[path]
	})
}

func follow(t *testing.T, s *Set, path string, wantAdded bool) {
	t.Helper()
	res := s.Follow([]string{path})
	if err := res.Missed[filepath.Clean(path)]; err != nil {
		t.Fatalf("follow %s: %v", filepath.Base(path), err)
	}
	added := len(res.Added) == 1 && res.Added[0] == filepath.Clean(path)
	if added != wantAdded {
		t.Fatalf("following %s anew = %v, want %v", filepath.Base(path), added, wantAdded)
	}
}

func newSet(t *testing.T) (*Set, *heard) {
	t.Helper()
	h := &heard{}
	s := New(h.notify)
	t.Cleanup(s.Close)
	return s, h
}

func storeThroughMapping(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	mapped, err := unix.Mmap(int(file.Fd()), 0, 3, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		return errors.Join(err, file.Close())
	}
	mapped[0] = 'z'
	return errors.Join(file.Close(), unix.Munmap(mapped))
}

// Every way of changing a followed file or folder reaches the caller.
func TestFollowedPathsAnnounceEveryChange(t *testing.T) {
	for name, tc := range map[string]struct {
		follow string
		change func(root string) error
	}{
		"write":  {"file", func(root string) error { return os.WriteFile(filepath.Join(root, "file"), []byte("two"), 0o600) }},
		"mapped": {"file", func(root string) error { return storeThroughMapping(filepath.Join(root, "file")) }},
		"replace": {"file", func(root string) error {
			next := filepath.Join(root, "next")
			return errors.Join(os.WriteFile(next, []byte("new"), 0o600), os.Rename(next, filepath.Join(root, "file")))
		}},
		"delete":         {"file", func(root string) error { return os.Remove(filepath.Join(root, "file")) }},
		"new entry":      {"sub", func(root string) error { return os.WriteFile(filepath.Join(root, "sub/new"), nil, 0o600) }},
		"entry deleted":  {"sub", func(root string) error { return os.Remove(filepath.Join(root, "sub/old")) }},
		"folder renamed": {"sub", func(root string) error { return os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "moved")) }},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, "sub"), 0o700))
			for _, rel := range []string{"file", "sub/old"} {
				testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, rel), []byte("one"), 0o600))
			}
			set, heard := newSet(t)
			followed := filepath.Join(root, tc.follow)
			follow(t, set, followed, true)
			testutil.FailErr(t, "change path", tc.change(root))
			heard.await(t, followed)
		})
	}
}

// Another file under a followed name is followed after the next Follow, even when
// the old file lives on under another name.
func TestFollowFollowsWhateverHasTheNameNow(t *testing.T) {
	root := t.TempDir()
	path, next := filepath.Join(root, "file"), filepath.Join(root, "next")
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte("one"), 0o600))
	testutil.FailErr(t, "keep the old file", os.Link(path, filepath.Join(root, "old")))
	set, _ := newSet(t)
	follow(t, set, path, true)
	follow(t, set, path, false)
	testutil.FailErr(t, "write replacement", os.WriteFile(next, []byte("two"), 0o600))
	testutil.FailErr(t, "replace file", os.Rename(next, path))
	follow(t, set, path, true)

	process.mu.Lock()
	info := process.entries[path].info
	process.mu.Unlock()
	current, err := os.Stat(path)
	testutil.FailErr(t, "stat replacement", err)
	if !os.SameFile(info, current) {
		t.Fatal("the set still follows the replaced file")
	}
}

type silentWatcher struct {
	nextID int
	done   chan struct{}
	once   sync.Once
}

func newSilentWatcher() (watcher, error) {
	return &silentWatcher{done: make(chan struct{})}, nil
}

func (w *silentWatcher) add(path string) (int, fs.FileInfo, *descriptors.Lease, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, nil, nil, err
	}
	w.nextID++
	return w.nextID, info, nil, nil
}

func (*silentWatcher) remove(int, *descriptors.Lease) {}

func (w *silentWatcher) stop() {
	w.once.Do(func() { close(w.done) })
}

func (w *silentWatcher) run(func(int, bool)) {
	<-w.done
}

// When another set arms a replaced path, the stale set's notify runs after the
// hub lock is released so calling back into the set cannot deadlock.
func TestReplacementNotifiesOtherSetAfterUnlock(t *testing.T) {
	t.Run("without kernel events", func(t *testing.T) {
		root := t.TempDir()
		path, next := filepath.Join(root, "file"), filepath.Join(root, "next")
		testutil.FailErr(t, "write file", os.WriteFile(path, []byte("one"), 0o600))
		testutil.FailErr(t, "keep the old file", os.Link(path, filepath.Join(root, "old")))

		h := &hub{
			newWatcher: newSilentWatcher,
			entries:    make(map[string]*entry),
			byID:       make(map[int]map[*entry]struct{}),
		}
		var notified atomic.Bool
		var first *Set
		first = &Set{
			hub: h,
			notify: func(p string) {
				if p != path {
					return
				}
				notified.Store(true)
				// Re-entering the hub from notify would deadlock if h.mu were still held.
				first.Close()
			},
			paths: make(map[string]struct{}),
		}
		second := &Set{hub: h, notify: func(string) {}, paths: make(map[string]struct{})}
		t.Cleanup(first.Close)
		t.Cleanup(second.Close)

		follow(t, first, path, true)
		testutil.FailErr(t, "write replacement", os.WriteFile(next, []byte("two"), 0o600))
		testutil.FailErr(t, "replace file", os.Rename(next, path))
		if notified.Load() {
			t.Fatal("silent watcher should not have notified before the replacement was armed")
		}
		follow(t, second, path, true)
		if !notified.Load() {
			t.Fatal("stale set was not notified when another set armed the replacement")
		}
	})

	t.Run("with real kernel events", func(t *testing.T) {
		root := t.TempDir()
		path, next := filepath.Join(root, "file"), filepath.Join(root, "next")
		testutil.FailErr(t, "write file", os.WriteFile(path, []byte("one"), 0o600))
		testutil.FailErr(t, "keep the old file", os.Link(path, filepath.Join(root, "old")))

		h := &hub{entries: make(map[string]*entry), byID: make(map[int]map[*entry]struct{})}
		var notified atomic.Bool
		var first *Set
		first = &Set{
			hub: h,
			notify: func(p string) {
				if p != path {
					return
				}
				notified.Store(true)
				// Re-entering the hub from notify would deadlock if h.mu were still held.
				first.Close()
			},
			paths: make(map[string]struct{}),
		}
		second := &Set{hub: h, notify: func(string) {}, paths: make(map[string]struct{})}
		t.Cleanup(first.Close)
		t.Cleanup(second.Close)

		follow(t, first, path, true)
		testutil.FailErr(t, "write replacement", os.WriteFile(next, []byte("two"), 0o600))
		testutil.FailErr(t, "replace file", os.Rename(next, path))
		follow(t, second, path, true)
		testutil.WaitFor(t, "stale set notified on replacement", notified.Load)
	})
}

// Sets share what they follow: closing one keeps the path for the other, a
// path dropped from Follow is given back, and a full hub still admits a path
// that it already follows.
func TestSetsShareFollowedPaths(t *testing.T) {
	root := t.TempDir()
	h := &hub{limit: 8, entries: make(map[string]*entry), byID: make(map[int]map[*entry]struct{})}
	set := func() *Set {
		return &Set{hub: h, notify: func(string) {}, paths: make(map[string]struct{})}
	}
	first, second := set(), set()
	t.Cleanup(first.Close)
	t.Cleanup(second.Close)
	firstPaths := []string{root}
	for n := 1; n < h.limit; n++ {
		path := filepath.Join(root, fmt.Sprint(n))
		testutil.FailErr(t, "create folder", os.Mkdir(path, 0o700))
		firstPaths = append(firstPaths, path)
	}
	res := first.Follow(firstPaths)
	if len(res.Added) != h.limit || len(res.Missed) != 0 {
		t.Fatalf("initial fill = added %d missed %v, want %d added", len(res.Added), res.Missed, h.limit)
	}
	beyond := t.TempDir()
	res = second.Follow([]string{beyond})
	if !errors.Is(res.Missed[beyond], ErrLimit) {
		t.Fatalf("a new path past the limit = %v, want ErrLimit", res.Missed[beyond])
	}
	follow(t, second, root, true)
	first.Close()
	if h.entries[root] == nil {
		t.Fatal("closing one set stopped the notices of another")
	}
	res = second.Follow([]string{root, beyond})
	if len(res.Added) != 1 || res.Added[0] != beyond || len(res.Missed) != 0 {
		t.Fatalf("follow root+beyond = added %v missed %v, want added [%s]", res.Added, res.Missed, beyond)
	}
	second.Follow(nil)
	if h.entries[root] != nil || h.entries[beyond] != nil || len(h.entries) != 0 {
		t.Fatal("a path dropped from Follow is still followed")
	}
	follow(t, second, beyond, true)
	testutil.FailErr(t, "remove folder", os.Remove(beyond))
	testutil.WaitFor(t, "the removed folder is given back", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.entries) == 0 && h.kernel == nil
	})
}

// Follow releases dropped paths before arming new ones so swapping near the
// limit succeeds, keeps paths present in both lists without a gap, and reports
// paths that truly exceed the limit.
func TestFollowReleasesDroppedBeforeArmingKeepsSharedAndReportsOverflow(t *testing.T) {
	root := t.TempDir()
	h := &hub{limit: 6, entries: make(map[string]*entry), byID: make(map[int]map[*entry]struct{})}
	other := &Set{hub: h, notify: func(string) {}, paths: make(map[string]struct{})}
	paneHeard := &heard{}
	pane := &Set{hub: h, notify: paneHeard.notify, paths: make(map[string]struct{})}
	t.Cleanup(other.Close)
	t.Cleanup(pane.Close)

	mkdir := func(name string) string {
		p := filepath.Join(root, name)
		testutil.FailErr(t, "mkdir "+name, os.Mkdir(p, 0o700))
		return p
	}
	held := []string{mkdir("h0"), mkdir("h1"), mkdir("h2")}
	res := other.Follow(held)
	if len(res.Added) != 3 || len(res.Missed) != 0 {
		t.Fatalf("other follow = added %d missed %v", len(res.Added), res.Missed)
	}

	kept := mkdir("kept")
	oldA, oldB := mkdir("old-a"), mkdir("old-b")
	newA, newB := mkdir("new-a"), mkdir("new-b")
	overflow := mkdir("overflow")

	res = pane.Follow([]string{kept, oldA, oldB})
	if len(res.Added) != 3 || len(res.Missed) != 0 {
		t.Fatalf("pane initial follow = added %v missed %v", res.Added, res.Missed)
	}
	h.mu.Lock()
	keptEntry := h.entries[kept]
	h.mu.Unlock()

	// Swap oldA+oldB for newA+newB at exact limit (3 + 3 = 6), keeping kept.
	res = pane.Follow([]string{kept, newA, newB})
	if len(res.Missed) != 0 {
		t.Fatalf("swap near limit missed %v, want none", res.Missed)
	}
	if len(res.Added) != 2 || res.Added[0] != newA || res.Added[1] != newB {
		t.Fatalf("swap near limit added = %v, want [%s %s]", res.Added, newA, newB)
	}
	h.mu.Lock()
	keptAfter := h.entries[kept]
	h.mu.Unlock()
	if keptAfter != keptEntry {
		t.Fatal("kept path lost and recreated its registration during Follow")
	}
	testutil.FailErr(t, "write in kept", os.WriteFile(filepath.Join(kept, "touch"), []byte("x"), 0o600))
	paneHeard.await(t, kept)

	// Truly over the limit: 3 (other) + 4 (pane) = 7 > 6.
	res = pane.Follow([]string{kept, newA, newB, overflow})
	if len(res.Added) != 0 {
		t.Fatalf("overflow follow added = %v, want empty", res.Added)
	}
	if !errors.Is(res.Missed[overflow], ErrLimit) {
		t.Fatalf("overflow missed[%s] = %v, want ErrLimit", overflow, res.Missed[overflow])
	}
}
