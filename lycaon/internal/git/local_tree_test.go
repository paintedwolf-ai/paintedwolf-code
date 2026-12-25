package git_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestLocalTreeReadsOnlySelectedHistoricalFiles(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	write := func(name, text string) {
		testutil.FailErr(t, "write fixture", os.WriteFile(filepath.Join(root, name), []byte(text), 0600))
	}
	write("a.py", "old")
	write("hidden.py", "never")
	testutil.FailErr(t, "symlink fixture", os.Symlink("a.py", filepath.Join(root, "b.py")))
	gittest.CommitAll(t, root, "base")
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for name, packed := range []bool{false, true} {
		t.Run([]string{"loose", "packed"}[name], func(t *testing.T) {
			if packed {
				gittest.Run(t, root, "gc", "--prune=now")
			}
			tree, err := git.OpenLocalTree(root, 1<<20)
			testutil.FailErr(t, "read HEAD", err)
			defer tree.Close()
			write("a.py", "edited")
			if !tree.Current() || tree.Revision() != head {
				t.Fatal("worktree edit changed pinned revision")
			}
			keep := func(name string, dir bool) bool { return name != "hidden.py" }
			count := 0
			unexpected := func(name string) { t.Errorf("%s is missing", name) }
			err = tree.Walk(t.Context(), 10, keep, func(name string, raw []byte) error {
				if name != "a.py" || string(raw) != "old" {
					t.Fatalf("unexpected entry %s=%q", name, raw)
				}
				count++
				return nil
			}, unexpected)
			testutil.FailErr(t, "walk base", err)
			if count != 1 {
				t.Fatalf("incorrect selection of %d paths", count)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := tree.Walk(ctx, 10, keep, nil, nil); !errors.Is(err, context.Canceled) {
				t.Fatalf("cancel: %v", err)
			}
			if packed {
				gittest.CommitAll(t, root, "advance")
				if tree.Current() {
					t.Fatal("stale snapshot")
				}
			}
		})
	}
}

func TestLocalTreeMetadataAuthority(t *testing.T) {
	outer := t.TempDir()
	gittest.Init(t, outer)
	testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(outer, "a.py"), []byte("outer"), 0600))
	gittest.CommitAll(t, outer, "outside")
	sub := filepath.Join(outer, "sub")
	testutil.FailErr(t, "subroot", os.Mkdir(sub, 0700))
	assertDenied := func() {
		t.Helper()
		if tree, err := git.OpenLocalTree(sub, 1<<20); err == nil {
			defer tree.Close()
			t.Fatal("attached subdirectory inherited outside metadata")
		}
	}
	assertDenied()
	meta := filepath.Join(sub, ".git")
	outside := filepath.Join(outer, ".git")
	testutil.FailErr(t, "linked metadata", os.WriteFile(meta, []byte("gitdir: "+outside+"\n"), 0600))
	assertDenied()
	testutil.FailErr(t, "replace fixture", os.Remove(meta))
	testutil.FailErr(t, "metadata link", os.Symlink(outside, meta))
	assertDenied()
}

// A pinned tree opens only from a committed branch or detached commit within
// its byte bound, follows no metadata link, and bounds each walk by entries.
func TestLocalTreeRefusesUnboundedOrIndirectReads(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	for _, args := range [][]any{{"relative", int64(1 << 20)}, {root, int64(0)}, {root, int64(1 << 20)}} {
		if tree, err := git.OpenLocalTree(args[0].(string), args[1].(int64)); err == nil {
			_ = tree.Close()
			t.Fatalf("opened %v without a committed tree", args)
		}
	}
	for i := range 3 {
		testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, "f"+strings.Repeat("x", i)+".py"), []byte("x"), 0600))
	}
	gittest.CommitAll(t, root, "base")
	if tree, err := git.OpenLocalTree(root, 8); err == nil {
		_ = tree.Close()
		t.Fatal("read a commit object above its byte bound")
	}
	tree, err := git.OpenLocalTree(root, 1<<20)
	testutil.FailErr(t, "open", err)
	all := func(string, bool) bool { return true }
	visited := 0
	if err := tree.Walk(t.Context(), 2, all, func(string, []byte) error { visited++; return nil }, nil); err == nil || visited != 2 {
		t.Fatalf("walk past its entry bound: %d visited, %v", visited, err)
	}
	stop := errors.New("stop")
	visited = 0
	if err := tree.Walk(t.Context(), 10, all, func(string, []byte) error { visited++; return stop }, nil); !errors.Is(err, stop) || visited != 1 {
		t.Fatalf("visit error not returned at once: %d visited, %v", visited, err)
	}
	_ = tree.Close()

	head := filepath.Join(root, ".git", "HEAD")
	commit := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for _, c := range []struct {
		head string
		open bool
	}{
		{commit + "\n", true},
		{"ref: refs/tags/base\n", false},
		{"ref: refs/heads/unborn\n", false},
	} {
		testutil.FailErr(t, "head", os.WriteFile(head, []byte(c.head), 0600))
		tree, err := git.OpenLocalTree(root, 1<<20)
		if (err == nil) != c.open {
			t.Fatalf("HEAD %q opened %v, want %v", c.head, err == nil, c.open)
		}
		if err == nil {
			if tree.Revision() != commit {
				t.Fatalf("detached revision %s, want %s", tree.Revision(), commit)
			}
			_ = tree.Close()
		}
	}
	outside := filepath.Join(t.TempDir(), "HEAD")
	testutil.FailErr(t, "outside head", os.WriteFile(outside, []byte(commit+"\n"), 0600))
	testutil.FailErr(t, "remove head", os.Remove(head))
	testutil.FailErr(t, "link head", os.Symlink(outside, head))
	if tree, err := git.OpenLocalTree(root, 1<<20); err == nil {
		_ = tree.Close()
		t.Fatal("followed a symlinked HEAD outside the metadata directory")
	}
}

// TestLocalTreeKeepsReadableEntries removes one object at a time. What it held
// is reported, and every other file is still visited.
func TestLocalTreeKeepsReadableEntries(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	for _, name := range []string{"a.py", "dir/b.py", "dir/c.py", "z.py"} {
		testutil.FailErr(t, "directory", os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700))
		testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	gittest.CommitAll(t, root, "base")
	for _, tc := range []struct{ missing, visited string }{
		{"a.py", "dir/b.py dir/c.py z.py"},
		{"dir/b.py", "a.py dir/c.py z.py"},
		{"dir", "a.py z.py"},
	} {
		id := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD:"+tc.missing))
		object := filepath.Join(root, ".git", "objects", id[:2], id[2:])
		aside := filepath.Join(t.TempDir(), "object")
		testutil.FailErr(t, "remove object", os.Rename(object, aside))
		tree, err := git.OpenLocalTree(root, 1<<20)
		testutil.FailErr(t, "open", err)
		var visited, missing []string
		err = tree.Walk(t.Context(), 100, func(string, bool) bool { return true }, func(name string, raw []byte) error {
			if string(raw) != name {
				t.Errorf("%s holds %q", name, raw)
			}
			visited = append(visited, name)
			return nil
		}, func(name string) { missing = append(missing, name) })
		testutil.FailErr(t, "walk without "+tc.missing, err)
		slices.Sort(visited)
		if strings.Join(visited, " ") != tc.visited || !slices.Equal(missing, []string{tc.missing}) {
			t.Errorf("without %s: visited %v, missing %v", tc.missing, visited, missing)
		}
		testutil.FailErr(t, "close", tree.Close())
		testutil.FailErr(t, "restore object", os.Rename(aside, object))
	}
}
