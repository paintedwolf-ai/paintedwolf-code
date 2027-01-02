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
	write("hidden.py", strings.Repeat("x", 5000))
	testutil.FailErr(t, "symlink fixture", os.Symlink("a.py", filepath.Join(root, "b.py")))
	gittest.CommitAll(t, root, "base")
	head := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD"))
	for name, packed := range []bool{false, true} {
		t.Run([]string{"loose", "packed"}[name], func(t *testing.T) {
			if packed {
				gittest.Run(t, root, "gc", "--prune=now")
			}
			tree, err := git.OpenLocalTree(root, 4096)
			testutil.FailErr(t, "read HEAD", err)
			defer tree.Close()
			write("a.py", "edited")
			if !tree.Current() || tree.Revision() != head {
				t.Fatal("worktree edit changed pinned revision")
			}
			keep := func(name string, dir bool) bool { return name != "hidden.py" }
			count := 0
			var seenOID string
			unexpected := func(name string) { t.Errorf("%s is missing", name) }
			err = tree.Walk(t.Context(), 10, keep, func(name, blob string) error {
				raw, err := tree.Blob(blob)
				testutil.FailErr(t, "read "+name, err)
				if size, err := tree.BlobSize(blob); err != nil || size != int64(len(raw)) {
					t.Fatalf("size of %s: %d, %v", name, size, err)
				}
				if name != "a.py" || string(raw) != "old" {
					t.Fatalf("unexpected entry %s=%q", name, raw)
				}
				if again, err := tree.Blob(blob); err != nil || string(again) != string(raw) {
					t.Fatalf("read %s again: %q, %v", name, again, err)
				}
				seenOID = blob
				count++
				return nil
			}, unexpected)
			testutil.FailErr(t, "walk base", err)
			if count != 1 {
				t.Fatalf("incorrect selection of %d paths", count)
			}
			// Including the oversized file must report ErrBlobTooLarge, proving
			// the excluded walk above never opened hidden.py.
			all := func(string, bool) bool { return true }
			if err := tree.Walk(t.Context(), 10, all, func(_, blob string) error {
				_, err := tree.Blob(blob)
				return err
			}, unexpected); !errors.Is(err, git.ErrBlobTooLarge) {
				t.Fatalf("walk including oversized hidden.py = %v, want ErrBlobTooLarge", err)
			}
			gotBlob, err := tree.Blob(seenOID)
			testutil.FailErr(t, "read blob by oid", err)
			if string(gotBlob) != "old" {
				t.Fatalf("Blob(%s) = %q, want %q", seenOID, gotBlob, "old")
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
	if tree, err := git.OpenLocalTree(root, 1<<20); err == nil {
		_ = tree.Close()
		t.Fatal("opened unborn repository without a committed tree")
	}
	for i := range 3 {
		testutil.FailErr(t, "fixture", os.WriteFile(filepath.Join(root, "f"+strings.Repeat("x", i)+".py"), []byte("x"), 0600))
	}
	gittest.CommitAll(t, root, "base")
	// Test relative path and zero byte limit against a repository with a real commit.
	relRoot := filepath.Base(root)
	for _, args := range [][]any{{relRoot, int64(1 << 20)}, {root, int64(0)}} {
		if tree, err := git.OpenLocalTree(args[0].(string), args[1].(int64)); err == nil {
			_ = tree.Close()
			t.Fatalf("opened %v with invalid path or byte bound", args)
		}
	}
	if tree, err := git.OpenLocalTree(root, 8); err == nil {
		_ = tree.Close()
		t.Fatal("read a commit object above its byte bound")
	}
	tree, err := git.OpenLocalTree(root, 1<<20)
	testutil.FailErr(t, "open", err)
	all := func(string, bool) bool { return true }
	visited := 0
	if err := tree.Walk(t.Context(), 2, all, func(string, string) error { visited++; return nil }, nil); err == nil || visited != 2 {
		t.Fatalf("walk past its entry bound: %d visited, %v", visited, err)
	}
	stop := errors.New("stop")
	visited = 0
	if err := tree.Walk(t.Context(), 10, all, func(string, string) error { visited++; return stop }, nil); !errors.Is(err, stop) || visited != 1 {
		t.Fatalf("visit error not returned at once: %d visited, %v", visited, err)
	}
	_ = tree.Close()

	// Create a real tag on the commit so HEAD -> refs/tags/base is refused
	// because it is a tag rather than because the ref is missing.
	gittest.Run(t, root, "tag", "base")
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

func TestLocalTreeWalkContinuesPastDamagedFolder(t *testing.T) {
	root := t.TempDir()
	gittest.Init(t, root)
	for _, name := range []string{"a/one.py", "b/damaged.py", "c/two.py"} {
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o700))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, name), []byte(name), 0o600))
	}
	gittest.CommitAll(t, root, "three folders")

	// Remove the middle folder's tree object so b is unreadable between good folders a and c.
	id := strings.TrimSpace(gittest.Run(t, root, "rev-parse", "HEAD:b"))
	object := filepath.Join(root, ".git", "objects", id[:2], id[2:])
	testutil.FailErr(t, "remove folder object", os.Remove(object))

	tree, err := git.OpenLocalTree(root, 1<<20)
	testutil.FailErr(t, "open", err)
	defer tree.Close()

	var visited, missing []string
	err = tree.Walk(t.Context(), 100, func(string, bool) bool { return true }, func(name, blob string) error {
		raw, err := tree.Blob(blob)
		testutil.FailErr(t, "read "+name, err)
		if string(raw) != name {
			t.Errorf("%s holds %q", name, raw)
		}
		visited = append(visited, name)
		return nil
	}, func(name string) {
		missing = append(missing, name)
	})
	testutil.FailErr(t, "walk with damaged folder", err)
	slices.Sort(visited)
	if !slices.Equal(visited, []string{"a/one.py", "c/two.py"}) {
		t.Fatalf("visited = %v, want [a/one.py c/two.py]", visited)
	}
	if !slices.Equal(missing, []string{"b"}) {
		t.Fatalf("missing = %v, want [b]", missing)
	}
}
