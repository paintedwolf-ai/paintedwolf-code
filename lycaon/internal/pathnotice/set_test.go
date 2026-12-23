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

func newSet(t *testing.T) (*Set, *heard) {
	t.Helper()
	h := &heard{}
	s := New(Wait, h.notify)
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
		"delete":           {"file", func(root string) error { return os.Remove(filepath.Join(root, "file")) }},
		"new entry":        {"sub", func(root string) error { return os.WriteFile(filepath.Join(root, "sub/new"), nil, 0o600) }},
		"entry deleted":    {"sub", func(root string) error { return os.Remove(filepath.Join(root, "sub/old")) }},
		"folder renamed":   {"sub", func(root string) error { return os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "moved")) }},
		"created far away": {"", func(root string) error { return os.MkdirAll(filepath.Join(root, "x/y/z"), 0o700) }},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			testutil.FailErr(t, "create folder", os.Mkdir(filepath.Join(root, "sub"), 0o700))
			for _, rel := range []string{"file", "sub/old"} {
				testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(root, rel), []byte("one"), 0o600))
			}
			set, heard := newSet(t)
			followed := filepath.Join(root, tc.follow)
			if tc.follow == "" {
				testutil.FailErr(t, "follow a missing path", set.ArmTo(root, "x/y/z"))
			} else {
				testutil.FailErr(t, "follow path", set.Arm(followed))
			}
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
	testutil.FailErr(t, "follow file", set.Arm(path))
	testutil.FailErr(t, "write replacement", os.WriteFile(next, []byte("two"), 0o600))
	testutil.FailErr(t, "replace file", os.Rename(next, path))
	testutil.FailErr(t, "follow replacement", set.Arm(path))

	process.mu.Lock()
	info := process.entries[path].info
	process.mu.Unlock()
	current, err := os.Stat(path)
	testutil.FailErr(t, "stat replacement", err)
	if !os.SameFile(info, current) {
		t.Fatal("the set still follows the replaced file")
	}
}

// Waits stop at their share, screens can still follow what they show, and
// closing a set gives back what no other set follows.
func TestSetsShareOneLimit(t *testing.T) {
	root := t.TempDir()
	h := &hub{entries: make(map[string]*entry), byID: make(map[int]map[*entry]struct{})}
	set := func(use Use) *Set {
		return &Set{hub: h, use: use, notify: func(string) {}, paths: make(map[string]uint64)}
	}
	for n := range Wait.limit() {
		h.entries[fmt.Sprintf("held-%d", n)] = &entry{}
	}
	wait, screen := set(Wait), set(Screen)
	if err := wait.Arm(root); !errors.Is(err, ErrLimit) {
		t.Fatalf("wait past its share = %v, want ErrLimit", err)
	}
	testutil.FailErr(t, "follow a shown folder", screen.Arm(root))
	testutil.FailErr(t, "share the shown folder", wait.Arm(root))
	screen.Close()
	if h.entries[root] == nil {
		t.Fatal("closing one set stopped the notices of another")
	}
	wait.Keep()
	wait.Keep()
	if h.entries[root] != nil || len(h.entries) != Wait.limit() {
		t.Fatal("a path that was not armed again is still followed")
	}
	clear(h.entries)
	h.stopIfIdle()
}
