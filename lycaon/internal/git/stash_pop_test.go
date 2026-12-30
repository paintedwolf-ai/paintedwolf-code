package git

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func initPopStashTestRepo(t *testing.T) (string, *Manager) {
	t.Helper()
	dir := t.TempDir()
	mgr := NewManager()
	testutil.FailErr(t, "git init", mgr.Init(t.Context(), dir))
	testutil.FailErr(t, "write seed", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("seed\n"), 0o644))
	gittest.Run(t, dir, "add", "shared.txt")
	gittest.Run(t, dir, "commit", "-m", "initial")
	return dir, mgr
}

func TestManagerPopStashPreservesEntryOnConflict(t *testing.T) {
	dir, mgr := initPopStashTestRepo(t)

	testutil.FailErr(t, "write stashed version", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("stashed version\n"), 0o644))
	gittest.Run(t, dir, "stash", "push", "-m", "conflict-stash", "--", "shared.txt")

	entriesBefore, err := mgr.ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes before pop", err)
	if len(entriesBefore) != 1 {
		t.Fatalf("expected 1 stash before pop, got %+v", entriesBefore)
	}
	wantOID := entriesBefore[0].OID

	testutil.FailErr(t, "write conflicting version", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("committed conflicting version\n"), 0o644))
	gittest.Run(t, dir, "add", "shared.txt")
	gittest.Run(t, dir, "commit", "-m", "conflicting commit")

	res, err := PopStashWith(t.Context(), dir, "stash@{0}", false, mgr.Operate)
	testutil.FailErr(t, "PopStashWith on conflicting stash", err)
	if res.OID != wantOID {
		t.Fatalf("PopStash OID = %q, want %q", res.OID, wantOID)
	}
	if res.Applied.Status != OperationConflicts {
		t.Fatalf("PopStash applied status = %q, want %q", res.Applied.Status, OperationConflicts)
	}
	if !slices.Contains(res.Applied.After.Conflicts, "shared.txt") {
		t.Fatalf("PopStash conflicts = %v, want shared.txt", res.Applied.After.Conflicts)
	}
	if res.DropAttempted {
		t.Fatal("PopStash attempted drop after apply ended in conflicts")
	}

	entriesAfter, err := mgr.ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes after conflicting pop", err)
	if len(entriesAfter) != 1 || entriesAfter[0].OID != wantOID {
		t.Fatalf("stashes after conflicting pop = %+v, want original stash %q preserved", entriesAfter, wantOID)
	}
}

func TestManagerPopStashAppliesAndDropsOnCleanApply(t *testing.T) {
	dir, mgr := initPopStashTestRepo(t)

	testutil.FailErr(t, "write clean stashed version", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("clean stashed version\n"), 0o644))
	gittest.Run(t, dir, "stash", "push", "-m", "clean-stash", "--", "shared.txt")

	res, err := PopStashWith(t.Context(), dir, "", false, mgr.Operate)
	testutil.FailErr(t, "PopStashWith on clean stash", err)
	if !res.Applied.Status.Succeeded() || !res.DropAttempted || !res.Dropped.Status.Succeeded() {
		t.Fatalf("clean PopStash = %+v, want succeeded apply and drop", res)
	}

	got, err := os.ReadFile(filepath.Join(dir, "shared.txt"))
	testutil.FailErr(t, "read shared.txt after pop", err)
	if string(got) != "clean stashed version\n" {
		t.Fatalf("shared.txt = %q, want clean stashed version", string(got))
	}

	entriesAfter, err := mgr.ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes after clean pop", err)
	if len(entriesAfter) != 0 {
		t.Fatalf("stashes after clean pop = %+v, want empty", entriesAfter)
	}
}

func TestManagerPopStashForwardsReinstateIndex(t *testing.T) {
	for _, tc := range []struct {
		name           string
		reinstateIndex bool
		wantStaged     bool
	}{
		{name: "reinstate_index_true", reinstateIndex: true, wantStaged: true},
		{name: "reinstate_index_false", reinstateIndex: false, wantStaged: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, mgr := initPopStashTestRepo(t)
			testutil.FailErr(t, "write staged version", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("staged version\n"), 0o644))
			gittest.Run(t, dir, "add", "shared.txt")
			testutil.FailErr(t, "write worktree version", os.WriteFile(filepath.Join(dir, "shared.txt"), []byte("worktree version\n"), 0o644))
			gittest.Run(t, dir, "stash", "push", "-m", "indexed-stash", "--", "shared.txt")

			res, err := PopStashWith(t.Context(), dir, "", tc.reinstateIndex, mgr.Operate)
			testutil.FailErr(t, "PopStashWith", err)
			if !res.Applied.Status.Succeeded() || !res.DropAttempted || !res.Dropped.Status.Succeeded() {
				t.Fatalf("PopStash = %+v, want succeeded apply and drop", res)
			}

			gotWorktree, err := os.ReadFile(filepath.Join(dir, "shared.txt"))
			testutil.FailErr(t, "read worktree shared.txt", err)
			if string(gotWorktree) != "worktree version\n" {
				t.Fatalf("worktree shared.txt = %q, want worktree version", string(gotWorktree))
			}

			stagedFiles := strings.TrimSpace(gittest.Run(t, dir, "diff", "--cached", "--name-only"))
			if tc.wantStaged {
				if stagedFiles != "shared.txt" {
					t.Fatalf("staged files = %q, want shared.txt when reinstateIndex=true", stagedFiles)
				}
				if gotIndex := gittest.Run(t, dir, "show", ":shared.txt"); gotIndex != "staged version\n" {
					t.Fatalf("index shared.txt = %q, want staged version", gotIndex)
				}
			} else if stagedFiles != "" {
				t.Fatalf("staged files = %q, want empty when reinstateIndex=false", stagedFiles)
			}
		})
	}
}
