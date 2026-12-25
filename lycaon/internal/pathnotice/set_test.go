//go:build darwin || linux

package pathnotice

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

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
	added, err := s.Arm(path)
	testutil.FailErr(t, "follow "+filepath.Base(path), err)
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

// Another file under a followed name is followed after the next Arm, even when
// the old file lives on under another name.
func TestArmFollowsWhateverHasTheNameNow(t *testing.T) {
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

// When another set arms a replaced path, the stale set's notify runs after the
// hub lock is released so calling back into the set cannot deadlock.
func TestReplacementNotifiesOtherSetAfterUnlock(t *testing.T) {
	root := t.TempDir()
	path, next := filepath.Join(root, "file"), filepath.Join(root, "next")
	testutil.FailErr(t, "write file", os.WriteFile(path, []byte("one"), 0o600))
	testutil.FailErr(t, "keep the old file", os.Link(path, filepath.Join(root, "old")))

	h := &hub{entries: make(map[string]*entry), byID: make(map[int]map[*entry]struct{})}
	var notified bool
	var first *Set
	first = &Set{
		hub: h,
		notify: func(p string) {
			if p != path {
				return
			}
			notified = true
			// Re-entering the hub from notify would deadlock if h.mu were still held.
			first.Close()
		},
		paths: make(map[string]uint64),
	}
	second := &Set{hub: h, notify: func(string) {}, paths: make(map[string]uint64)}
	t.Cleanup(first.Close)
	t.Cleanup(second.Close)

	follow(t, first, path, true)
	testutil.FailErr(t, "write replacement", os.WriteFile(next, []byte("two"), 0o600))
	testutil.FailErr(t, "replace file", os.Rename(next, path))
	follow(t, second, path, true)
	if !notified {
		t.Fatal("stale set was not notified when another set armed the replacement")
	}
}

// Sets share what they follow: closing one keeps the path for the other, a
// path that is not armed again is given back, and a full hub still admits a
// path that it already follows.
func TestSetsShareFollowedPaths(t *testing.T) {
	root := t.TempDir()
	h := &hub{entries: make(map[string]*entry), byID: make(map[int]map[*entry]struct{})}
	set := func() *Set {
		return &Set{hub: h, notify: func(string) {}, paths: make(map[string]uint64)}
	}
	first, second := set(), set()
	t.Cleanup(first.Close)
	t.Cleanup(second.Close)
	follow(t, first, root, true)
	for n := len(h.entries); n < maxPaths; n++ {
		path := filepath.Join(root, fmt.Sprint(n))
		testutil.FailErr(t, "create folder", os.Mkdir(path, 0o700))
		follow(t, first, path, true)
	}
	beyond := t.TempDir()
	if _, err := second.Arm(beyond); !errors.Is(err, ErrLimit) {
		t.Fatalf("a new path past the limit = %v, want ErrLimit", err)
	}
	follow(t, second, root, true)
	first.Close()
	if h.entries[root] == nil {
		t.Fatal("closing one set stopped the notices of another")
	}
	follow(t, second, beyond, true)
	second.Keep()
	second.Keep()
	if h.entries[root] != nil || h.entries[beyond] != nil || len(h.entries) != 0 {
		t.Fatal("a path that was not armed again is still followed")
	}
	follow(t, second, beyond, true)
	testutil.FailErr(t, "remove folder", os.Remove(beyond))
	testutil.WaitFor(t, "the removed folder is given back", func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.entries) == 0 && h.kernel == nil
	})
}
