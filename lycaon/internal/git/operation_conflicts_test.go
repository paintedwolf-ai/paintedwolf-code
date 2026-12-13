package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func initConflictRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gittest.Init(t, dir)
	gittest.Run(t, dir, "config", "user.name", "Test")
	gittest.Run(t, dir, "config", "user.email", "test@example.com")
	writeConflictFile(t, dir, "shared.txt", "base\n")
	writeConflictFile(t, dir, "sub dir/spaced file.txt", "base-spaced\n")
	writeConflictFile(t, dir, "dm.txt", "base-dm\n")
	writeConflictFile(t, dir, "local.txt", "base-local\n")
	gittest.Run(t, dir, "add", "--", "shared.txt", "sub dir/spaced file.txt", "dm.txt", "local.txt")
	gittest.Run(t, dir, "commit", "-m", "Initial")
	gittest.Run(t, dir, "branch", "-M", "main")
	return dir
}

func writeConflictFile(t *testing.T, dir, rel, body string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0o755))
	testutil.FailErr(t, "write "+rel, os.WriteFile(full, []byte(body), 0o644))
}

func readConflictFile(t *testing.T, dir, rel string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	testutil.FailErr(t, "read "+rel, err)
	return string(raw)
}

func assertPrecondition(t *testing.T, err error, wantReason string) {
	t.Helper()
	var opErr *OperationError
	if !errors.As(err, &opErr) {
		t.Fatalf("expected OperationError %q, got %v", wantReason, err)
	}
	if opErr.Reason != wantReason {
		t.Fatalf("OperationError reason = %q, want %q", opErr.Reason, wantReason)
	}
}

func TestOperationConflictSideCheckoutAndRestore(t *testing.T) {
	t.Parallel()
	dir := initConflictRepo(t)
	gittest.Run(t, dir, "checkout", "-b", "feature")
	writeConflictFile(t, dir, "shared.txt", "feature-shared\n")
	writeConflictFile(t, dir, "sub dir/spaced file.txt", "feature-spaced\n")
	testutil.FailErr(t, "remove dm", os.Remove(filepath.Join(dir, "dm.txt")))
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-m", "Feature")

	gittest.Run(t, dir, "checkout", "main")
	writeConflictFile(t, dir, "shared.txt", "main-shared\n")
	writeConflictFile(t, dir, "sub dir/spaced file.txt", "main-spaced\n")
	writeConflictFile(t, dir, "dm.txt", "main-dm\n")
	gittest.Run(t, dir, "add", "-A")
	gittest.Run(t, dir, "commit", "-m", "Main")

	mgr := NewManager()
	mergeRes, err := mgr.Operate(t.Context(), dir, OperationRequest{Kind: "merge", Ref: "feature"})
	testutil.FailErr(t, "merge conflict", err)
	if mergeRes.Status != "conflicts" || len(mergeRes.After.Conflicts) != 3 {
		t.Fatalf("expected 3 conflicts, got %+v", mergeRes)
	}

	// Refusal guards on invalid conflict-side requests.
	_, err = mgr.Operate(t.Context(), dir, OperationRequest{Kind: "checkout", Action: "paths", ConflictSide: "bogus", Paths: []string{"shared.txt"}})
	assertPrecondition(t, err, "invalid_conflict_side")
	_, err = mgr.Operate(t.Context(), dir, OperationRequest{Kind: "checkout", Action: "paths", ConflictSide: "ours", Ref: "HEAD", Paths: []string{"shared.txt"}})
	assertPrecondition(t, err, "conflict_side_with_ref")
	_, err = mgr.Operate(t.Context(), dir, OperationRequest{Kind: "restore", ConflictSide: "bogus", Paths: []string{"shared.txt"}})
	assertPrecondition(t, err, "invalid_conflict_side")
	_, err = mgr.Operate(t.Context(), dir, OperationRequest{Kind: "restore", ConflictSide: "ours", Ref: "HEAD", Paths: []string{"shared.txt"}})
	assertPrecondition(t, err, "conflict_side_with_ref")
	_, err = mgr.Operate(t.Context(), dir, OperationRequest{Kind: "restore", ConflictSide: "ours"})
	assertPrecondition(t, err, "explicit_paths_required")
	_, err = mgr.Operate(t.Context(), dir, OperationRequest{Kind: "restore", ConflictSide: "ours", Paths: []string{"../escape"}})
	assertPrecondition(t, err, "explicit_repository_paths_required")

	// checkout --ours on multiple paths including spaces reviews worktree changes and leaves index unresolved.
	var reviewed []string
	res, err := mgr.Operate(t.Context(), dir, OperationRequest{
		Kind:         "checkout",
		Action:       "paths",
		ConflictSide: "ours",
		Paths:        []string{"shared.txt", "sub dir/spaced file.txt"},
		Review: func(_ context.Context, files []RestoreFile) error {
			for _, f := range files {
				if !f.IndexOnly {
					reviewed = append(reviewed, f.Path)
				}
			}
			return nil
		},
	})
	testutil.FailErr(t, "checkout --ours", err)
	if res.Status != "completed" || res.ExitCode != 0 {
		t.Fatalf("checkout --ours = %+v", res)
	}
	if len(reviewed) != 2 {
		t.Fatalf("reviewed worktree files = %v, want 2", reviewed)
	}
	if got := readConflictFile(t, dir, "shared.txt"); got != "main-shared\n" {
		t.Fatalf("shared.txt = %q, want main-shared", got)
	}
	if got := readConflictFile(t, dir, "sub dir/spaced file.txt"); got != "main-spaced\n" {
		t.Fatalf("spaced file = %q, want main-spaced", got)
	}
	if len(res.After.Conflicts) != 3 {
		t.Fatalf("index should remain unresolved after checkout --ours: %+v", res.After.Conflicts)
	}

	// Repeating checkout --ours when worktree already matches is a no-op.
	noopRes, err := mgr.Operate(t.Context(), dir, OperationRequest{
		Kind:         "checkout",
		Action:       "paths",
		ConflictSide: "ours",
		Paths:        []string{"shared.txt"},
	})
	testutil.FailErr(t, "checkout --ours noop", err)
	if noopRes.Status != "no_op" {
		t.Fatalf("expected no_op, got %+v", noopRes)
	}

	// restore --theirs switches worktree content to stage 3 while keeping index unresolved.
	restoreRes, err := mgr.Operate(t.Context(), dir, OperationRequest{
		Kind:         "restore",
		ConflictSide: "theirs",
		Paths:        []string{"shared.txt", "sub dir/spaced file.txt"},
	})
	testutil.FailErr(t, "restore --theirs", err)
	if restoreRes.Status != "completed" || restoreRes.ExitCode != 0 {
		t.Fatalf("restore --theirs = %+v", restoreRes)
	}
	if got := readConflictFile(t, dir, "shared.txt"); got != "feature-shared\n" {
		t.Fatalf("shared.txt = %q, want feature-shared", got)
	}
	if got := readConflictFile(t, dir, "sub dir/spaced file.txt"); got != "feature-spaced\n" {
		t.Fatalf("spaced file = %q, want feature-spaced", got)
	}
	if len(restoreRes.After.Conflicts) != 3 {
		t.Fatalf("index should remain unresolved after restore --theirs: %+v", restoreRes.After.Conflicts)
	}

	// Missing stage 3 on delete/modify conflict: checkout fails cleanly, restore matches Git's no-op.
	missingCheckout, err := mgr.Operate(t.Context(), dir, OperationRequest{
		Kind:         "checkout",
		Action:       "paths",
		ConflictSide: "theirs",
		Paths:        []string{"dm.txt"},
	})
	testutil.FailErr(t, "checkout missing stage", err)
	if missingCheckout.Status != "failed" || missingCheckout.ExitCode == 0 || missingCheckout.Attempted {
		t.Fatalf("expected unattempted failed checkout on missing stage, got %+v", missingCheckout)
	}
	missingRestore, err := mgr.Operate(t.Context(), dir, OperationRequest{
		Kind:         "restore",
		ConflictSide: "theirs",
		Paths:        []string{"dm.txt"},
	})
	testutil.FailErr(t, "restore missing stage", err)
	if missingRestore.ExitCode != 0 {
		t.Fatalf("restore missing stage exit = %d, want 0", missingRestore.ExitCode)
	}

	// Partial staging resolves one file while other conflicts remain.
	addOne, err := mgr.Operate(t.Context(), dir, OperationRequest{Kind: "add", Paths: []string{"shared.txt"}})
	testutil.FailErr(t, "partial add", err)
	if addOne.Status != "completed" || len(addOne.After.Conflicts) != 2 {
		t.Fatalf("partial add = %+v", addOne)
	}
}

func TestOperationMergeAutostashLifecycleAndReapplyConflict(t *testing.T) {
	t.Parallel()
	mgr := NewManager()

	// 1. Clean start with Autostash succeeds without creating a stash.
	cleanDir := initConflictRepo(t)
	gittest.Run(t, cleanDir, "checkout", "-b", "feature")
	writeConflictFile(t, cleanDir, "shared.txt", "feature\n")
	gittest.Run(t, cleanDir, "commit", "-a", "-m", "Feature")
	gittest.Run(t, cleanDir, "checkout", "main")
	cleanRes, err := mgr.Operate(t.Context(), cleanDir, OperationRequest{Kind: "merge", Ref: "feature", Autostash: true})
	testutil.FailErr(t, "clean merge autostash", err)
	if cleanRes.Status != "completed" || cleanRes.After.Stash != "" {
		t.Fatalf("clean merge autostash = %+v", cleanRes)
	}

	// 2. Dirty staged + unstaged start with Autostash merges and reapplies cleanly.
	dirtyDir := initConflictRepo(t)
	gittest.Run(t, dirtyDir, "checkout", "-b", "feature")
	writeConflictFile(t, dirtyDir, "shared.txt", "feature\n")
	gittest.Run(t, dirtyDir, "commit", "-a", "-m", "Feature")
	gittest.Run(t, dirtyDir, "checkout", "main")
	writeConflictFile(t, dirtyDir, "local.txt", "staged-local\n")
	gittest.Run(t, dirtyDir, "add", "local.txt")
	writeConflictFile(t, dirtyDir, "local.txt", "unstaged-local\n")
	dirtyRes, err := mgr.Operate(t.Context(), dirtyDir, OperationRequest{Kind: "merge", Ref: "feature", Autostash: true})
	testutil.FailErr(t, "dirty merge autostash", err)
	if dirtyRes.Status != "completed" || dirtyRes.After.Stash != "" {
		t.Fatalf("dirty merge autostash = %+v", dirtyRes)
	}
	if got := readConflictFile(t, dirtyDir, "local.txt"); got != "unstaged-local\n" {
		t.Fatalf("local.txt after autostash = %q", got)
	}
	if got := readConflictFile(t, dirtyDir, "shared.txt"); got != "feature\n" {
		t.Fatalf("shared.txt after merge = %q", got)
	}

	// 3. Merge conflict with Autostash: retry refused, abort restores local work, retry abort refused.
	abortDir := initConflictRepo(t)
	gittest.Run(t, abortDir, "checkout", "-b", "feature")
	writeConflictFile(t, abortDir, "shared.txt", "feature\n")
	gittest.Run(t, abortDir, "commit", "-a", "-m", "Feature")
	gittest.Run(t, abortDir, "checkout", "main")
	writeConflictFile(t, abortDir, "shared.txt", "main\n")
	gittest.Run(t, abortDir, "commit", "-a", "-m", "Main")
	writeConflictFile(t, abortDir, "local.txt", "dirty-before-conflict\n")

	conflictRes, err := mgr.Operate(t.Context(), abortDir, OperationRequest{Kind: "merge", Ref: "feature", Autostash: true})
	testutil.FailErr(t, "merge autostash conflict", err)
	if conflictRes.Status != "conflicts" || conflictRes.After.MergeHead == "" {
		t.Fatalf("expected conflict with MERGE_HEAD, got %+v", conflictRes)
	}
	if _, err := os.Stat(filepath.Join(abortDir, ".git", "MERGE_AUTOSTASH")); err != nil {
		t.Fatalf("MERGE_AUTOSTASH missing: %v", err)
	}
	// Retrying merge while active is refused before any second merge or stash.
	_, err = mgr.Operate(t.Context(), abortDir, OperationRequest{Kind: "merge", Ref: "feature", Autostash: true})
	assertPrecondition(t, err, "merge_in_progress")

	abortRes, err := mgr.Operate(t.Context(), abortDir, OperationRequest{Kind: "merge", Action: "abort"})
	testutil.FailErr(t, "merge abort", err)
	if abortRes.Status != "completed" || abortRes.After.MergeHead != "" {
		t.Fatalf("merge abort = %+v", abortRes)
	}
	if got := readConflictFile(t, abortDir, "local.txt"); got != "dirty-before-conflict\n" {
		t.Fatalf("local.txt not restored on abort: %q", got)
	}
	_, err = mgr.Operate(t.Context(), abortDir, OperationRequest{Kind: "merge", Action: "abort"})
	assertPrecondition(t, err, "no_merge_in_progress")

	// 4. Conflict while reapplying autostash retains recoverable stash and conflict state.
	reapplyDir := initConflictRepo(t)
	gittest.Run(t, reapplyDir, "checkout", "-b", "feature")
	writeConflictFile(t, reapplyDir, "shared.txt", "feature\n")
	writeConflictFile(t, reapplyDir, "local.txt", "feature-local\n")
	gittest.Run(t, reapplyDir, "commit", "-a", "-m", "Feature")
	gittest.Run(t, reapplyDir, "checkout", "main")
	writeConflictFile(t, reapplyDir, "local.txt", "dirty-local\n")

	reapplyRes, err := mgr.Operate(t.Context(), reapplyDir, OperationRequest{Kind: "merge", Mode: "no_ff", Ref: "feature", Autostash: true})
	testutil.FailErr(t, "merge autostash reapply conflict", err)
	if reapplyRes.Status != "conflicts" || reapplyRes.After.MergeHead != "" || reapplyRes.After.Stash == "" {
		t.Fatalf("expected reapply conflict with retained stash and cleared MERGE_HEAD, got %+v", reapplyRes)
	}
	if len(reapplyRes.After.Conflicts) != 1 || reapplyRes.After.Conflicts[0] != "local.txt" {
		t.Fatalf("conflicts = %v, want [local.txt]", reapplyRes.After.Conflicts)
	}
	out, code, err := gitexec.Run(t.Context(), reapplyDir, []string{"stash", "list"}, hermeticOpts(0))
	testutil.FailErr(t, "stash list", err)
	if code != 0 || !strings.Contains(string(out), "autostash") {
		t.Fatalf("stash list = %q (code %d), want autostash entry", out, code)
	}
	// Stash pop precondition on unresolved entries remains enforced.
	_, err = mgr.Operate(t.Context(), reapplyDir, OperationRequest{Kind: "stash", Action: "apply", Ref: "stash@{0}"})
	assertPrecondition(t, err, "unresolved_conflicts")
}
