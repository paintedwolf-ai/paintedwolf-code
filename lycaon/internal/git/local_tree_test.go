package git_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
			err = tree.Walk(t.Context(), 10, keep, func(name string, raw []byte) error {
				if name != "a.py" || string(raw) != "old" {
					t.Fatalf("unexpected entry %s=%q", name, raw)
				}
				count++
				return nil
			})
			testutil.FailErr(t, "walk base", err)
			if count != 1 {
				t.Fatalf("incorrect selection of %d paths", count)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := tree.Walk(ctx, 10, keep, nil); !errors.Is(err, context.Canceled) {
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
