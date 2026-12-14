package git

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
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
	if conflictRes.Status != "conflicts" || conflictRes.After.MergeHead == "" || conflictRes.After.MergeAutostash == "" {
		t.Fatalf("expected conflict with MERGE_HEAD and MERGE_AUTOSTASH, got %+v", conflictRes)
	}
	rawMA, err := os.ReadFile(filepath.Join(abortDir, ".git", "MERGE_AUTOSTASH"))
	testutil.FailErr(t, "read MERGE_AUTOSTASH", err)
	if strings.TrimSpace(string(rawMA)) != conflictRes.After.MergeAutostash {
		t.Fatalf("MERGE_AUTOSTASH file = %q, observed = %q", strings.TrimSpace(string(rawMA)), conflictRes.After.MergeAutostash)
	}
	// Retrying merge while active is refused before any second merge or stash.
	_, err = mgr.Operate(t.Context(), abortDir, OperationRequest{Kind: "merge", Ref: "feature", Autostash: true})
	assertPrecondition(t, err, "merge_in_progress")

	abortRes, err := mgr.Operate(t.Context(), abortDir, OperationRequest{Kind: "merge", Action: "abort"})
	testutil.FailErr(t, "merge abort", err)
	if abortRes.Status != "completed" || abortRes.After.MergeHead != "" || abortRes.After.MergeAutostash != "" {
		t.Fatalf("merge abort = %+v", abortRes)
	}
	if got := readConflictFile(t, abortDir, "local.txt"); got != "dirty-before-conflict\n" {
		t.Fatalf("local.txt not restored on abort: %q", got)
	}
	_, err = mgr.Operate(t.Context(), abortDir, OperationRequest{Kind: "merge", Action: "abort"})
	assertPrecondition(t, err, "no_merge_in_progress")

	// 4. Conflict while reapplying autostash retains recoverable stash, conflict state, and pre-existing regular stash.
	reapplyDir := initConflictRepo(t)
	writeConflictFile(t, reapplyDir, "stash-keep.txt", "regular-stash-body\n")
	gittest.Run(t, reapplyDir, "stash", "push", "-u", "-m", "pre-existing-regular-stash")
	preStashOID := strings.TrimSpace(gittest.Run(t, reapplyDir, "rev-parse", "refs/stash"))
	gittest.Run(t, reapplyDir, "checkout", "-b", "feature")
	writeConflictFile(t, reapplyDir, "shared.txt", "feature\n")
	writeConflictFile(t, reapplyDir, "local.txt", "feature-local\n")
	gittest.Run(t, reapplyDir, "commit", "-a", "-m", "Feature")
	gittest.Run(t, reapplyDir, "checkout", "main")
	writeConflictFile(t, reapplyDir, "local.txt", "dirty-local\n")

	reapplyRes, err := mgr.Operate(t.Context(), reapplyDir, OperationRequest{Kind: "merge", Mode: "no_ff", Ref: "feature", Autostash: true})
	testutil.FailErr(t, "merge autostash reapply conflict", err)
	if reapplyRes.Status != "conflicts" || reapplyRes.After.MergeHead != "" || reapplyRes.After.MergeAutostash != "" || reapplyRes.After.Stash == "" {
		t.Fatalf("expected reapply conflict with retained stash and cleared merge refs, got %+v", reapplyRes)
	}
	if reapplyRes.After.Stash == preStashOID {
		t.Fatalf("autostash should be pushed above pre-existing stash %s", preStashOID)
	}
	if len(reapplyRes.After.Conflicts) != 1 || reapplyRes.After.Conflicts[0] != "local.txt" {
		t.Fatalf("conflicts = %v, want [local.txt]", reapplyRes.After.Conflicts)
	}
	if gotPre := strings.TrimSpace(gittest.Run(t, reapplyDir, "rev-parse", "stash@{1}")); gotPre != preStashOID {
		t.Fatalf("pre-existing stash@{1} = %q, want %q", gotPre, preStashOID)
	}
	if gotBody := gittest.Run(t, reapplyDir, "show", preStashOID+"^3:stash-keep.txt"); gotBody != "regular-stash-body\n" {
		t.Fatalf("pre-existing stash content = %q, want regular-stash-body", gotBody)
	}
	out, code, err := gitexec.Run(t.Context(), reapplyDir, []string{"stash", "list"}, hermeticOpts(0))
	testutil.FailErr(t, "stash list", err)
	if code != 0 || !strings.Contains(string(out), "autostash") || !strings.Contains(string(out), "pre-existing-regular-stash") {
		t.Fatalf("stash list = %q (code %d), want both autostash and pre-existing stash", out, code)
	}
	// Stash pop precondition on unresolved entries remains enforced.
	_, err = mgr.Operate(t.Context(), reapplyDir, OperationRequest{Kind: "stash", Action: "apply", Ref: "stash@{0}"})
	assertPrecondition(t, err, "unresolved_conflicts")
}

func TestOperationInterruptedMergeAutostashBeforeMergeHead(t *testing.T) {
	t.Parallel()
	mgr := NewManager()
	dir := initConflictRepo(t)
	writeConflictFile(t, dir, "stash-keep.txt", "keep-regular-stash\n")
	gittest.Run(t, dir, "stash", "push", "-u", "-m", "regular-stash")
	preStashOID := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "refs/stash"))

	gittest.Run(t, dir, "checkout", "-b", "feature")
	writeConflictFile(t, dir, "shared.txt", "feature\n")
	gittest.Run(t, dir, "commit", "-a", "-m", "Feature")
	gittest.Run(t, dir, "checkout", "main")
	headBefore := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))

	// Simulate a merge --autostash interrupted after recording MERGE_AUTOSTASH and before MERGE_HEAD exists.
	writeConflictFile(t, dir, "local.txt", "interrupted-local-work\n")
	autoStashOID := strings.TrimSpace(gittest.Run(t, dir, "stash", "create", "autostash"))
	if !validObjectID(autoStashOID) {
		t.Fatalf("invalid autostash OID %q", autoStashOID)
	}
	gittest.Run(t, dir, "checkout", "--", "local.txt")
	testutil.FailErr(t, "write MERGE_AUTOSTASH", os.WriteFile(filepath.Join(dir, ".git", "MERGE_AUTOSTASH"), []byte(autoStashOID+"\n"), 0o644))

	meta, err := readRepositoryMetadata(t.Context(), dir)
	testutil.FailErr(t, "read metadata", err)
	if meta.MergeHead != "" || !meta.MergeAutostashPresent || meta.MergeAutostash != autoStashOID || meta.Stash != preStashOID {
		t.Fatalf("observed metadata = %+v, want MergeHead=\"\" MergeAutostashPresent=true MergeAutostash=%s Stash=%s", meta, autoStashOID, preStashOID)
	}

	// Next merge, abort, and continue requests cannot overwrite MERGE_AUTOSTASH or replay a merge;
	// every precondition identifies the recoverable MERGE_AUTOSTASH object ID via ObjectID (not Paths).
	for _, req := range []OperationRequest{
		{Kind: "merge", Ref: "feature", Autostash: true},
		{Kind: "merge", Ref: "feature"},
		{Kind: "merge", Action: "abort"},
		{Kind: "merge", Action: "abort"},
		{Kind: "merge", Action: "continue"},
	} {
		_, err = mgr.Operate(t.Context(), dir, req)
		var opErr *OperationError
		if !errors.As(err, &opErr) || opErr.Reason != "merge_autostash_in_progress" || opErr.ObjectID != autoStashOID || len(opErr.Paths) != 0 {
			t.Fatalf("req %+v: expected merge_autostash_in_progress ObjectID=%s Paths=[], got %v", req, autoStashOID, err)
		}
	}

	// Bundled git merge --abort also fails without MERGE_HEAD and preserves MERGE_AUTOSTASH and refs/stash.
	out, code, err := gitexec.Run(t.Context(), dir, []string{"merge", "--abort"}, hermeticOpts(0))
	testutil.FailErr(t, "bundled git merge --abort", err)
	if code == 0 || !strings.Contains(string(out), "MERGE_HEAD") {
		t.Fatalf("bundled merge --abort = code %d out %q, want missing MERGE_HEAD failure", code, out)
	}
	if raw, err := os.ReadFile(filepath.Join(dir, ".git", "MERGE_AUTOSTASH")); err != nil || strings.TrimSpace(string(raw)) != autoStashOID {
		t.Fatalf("MERGE_AUTOSTASH altered: %q err=%v", strings.TrimSpace(string(raw)), err)
	}
	if gotHead := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD")); gotHead != headBefore {
		t.Fatalf("HEAD moved: %s vs %s", gotHead, headBefore)
	}
	if gotLocal := readConflictFile(t, dir, "local.txt"); gotLocal != "base-local\n" {
		t.Fatalf("worktree altered by refused merge/abort: %q", gotLocal)
	}
	if gotPre := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "refs/stash")); gotPre != preStashOID {
		t.Fatalf("refs/stash = %q, want preserved %q", gotPre, preStashOID)
	}
	if gotBody := gittest.Run(t, dir, "show", preStashOID+"^3:stash-keep.txt"); gotBody != "keep-regular-stash\n" {
		t.Fatalf("pre-existing stash content = %q, want keep-regular-stash", gotBody)
	}

	// Explicit stash apply using the reported MERGE_AUTOSTASH OID recovers local work without touching refs/stash.
	applyRes, err := mgr.Operate(t.Context(), dir, OperationRequest{Kind: "stash", Action: "apply", Ref: autoStashOID})
	testutil.FailErr(t, "explicit stash apply recovery", err)
	if applyRes.Status != "completed" || applyRes.After.Stash != preStashOID {
		t.Fatalf("explicit stash apply = %+v", applyRes)
	}
	if got := readConflictFile(t, dir, "local.txt"); got != "interrupted-local-work\n" {
		t.Fatalf("recovered local.txt = %q, want interrupted-local-work", got)
	}

	// Malformed, missing-object, ordinary-commit, and ordinary 2-parent merge-commit
	// MERGE_AUTOSTASH markers are safely refused as merge_autostash_invalid without
	// surfacing ObjectID or echoing raw file contents.
	gittest.Run(t, dir, "checkout", "--", "local.txt")
	testutil.FailErr(t, "clear MERGE_AUTOSTASH", os.Remove(filepath.Join(dir, ".git", "MERGE_AUTOSTASH")))
	gittest.Run(t, dir, "checkout", "-b", "merge-parent-check")
	writeConflictFile(t, dir, "unrelated.txt", "diverged\n")
	gittest.Run(t, dir, "add", "unrelated.txt")
	gittest.Run(t, dir, "commit", "-m", "Diverge")
	gittest.Run(t, dir, "merge", "--no-ff", "-m", "Merge feature for parent check", "feature")
	mergeCommitOID := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
	gittest.Run(t, dir, "checkout", "main")
	for _, tc := range []struct {
		name        string
		marker      string
		wantParsed  string
		rawFragment string
	}{
		{"malformed", "corrupted-marker-not-an-oid\n", "", "corrupted-marker"},
		{"missing object", strings.Repeat("a", 40) + "\n", strings.Repeat("a", 40), strings.Repeat("a", 40)},
		{"ordinary commit", headBefore + "\n", headBefore, headBefore},
		{"ordinary merge commit", mergeCommitOID + "\n", mergeCommitOID, mergeCommitOID},
	} {
		testutil.FailErr(t, tc.name+": write MERGE_AUTOSTASH", os.WriteFile(filepath.Join(dir, ".git", "MERGE_AUTOSTASH"), []byte(tc.marker), 0o644))
		badMeta, err := readRepositoryMetadata(t.Context(), dir)
		testutil.FailErr(t, tc.name+": read metadata", err)
		if !badMeta.MergeAutostashPresent || badMeta.MergeAutostash != tc.wantParsed {
			t.Fatalf("%s: metadata = %+v, want MergeAutostashPresent=true MergeAutostash=%q", tc.name, badMeta, tc.wantParsed)
		}
		_, err = mgr.Operate(t.Context(), dir, OperationRequest{Kind: "merge", Ref: "feature", Autostash: true})
		var badOpErr *OperationError
		if !errors.As(err, &badOpErr) || badOpErr.Reason != "merge_autostash_invalid" || badOpErr.ObjectID != "" || len(badOpErr.Paths) != 0 {
			t.Fatalf("%s: refusal = %v, want merge_autostash_invalid with empty ObjectID/Paths", tc.name, err)
		}
		if strings.Contains(err.Error(), tc.rawFragment) {
			t.Fatalf("%s: refusal error echoed marker content %q: %v", tc.name, tc.rawFragment, err)
		}
	}
}

func TestOperationRebaseContinueDetachedAndMetadataGuards(t *testing.T) {
	t.Parallel()
	mgr := NewManager()

	// 1. Normal detached-HEAD rebase continuation succeeds.
	detachedDir := initConflictRepo(t)
	gittest.Run(t, detachedDir, "checkout", "-b", "topic")
	writeConflictFile(t, detachedDir, "shared.txt", "topic\n")
	gittest.Run(t, detachedDir, "commit", "-a", "-m", "Topic")
	topicOID := strings.TrimSpace(gittest.Run(t, detachedDir, "rev-parse", "HEAD"))
	gittest.Run(t, detachedDir, "checkout", "main")
	writeConflictFile(t, detachedDir, "shared.txt", "main\n")
	gittest.Run(t, detachedDir, "commit", "-a", "-m", "Main")
	gittest.Run(t, detachedDir, "checkout", "--detach", topicOID)

	rb, err := mgr.Operate(t.Context(), detachedDir, OperationRequest{Kind: "rebase", Ref: "main"})
	testutil.FailErr(t, "detached rebase conflict", err)
	if rb.Status != "conflicts" {
		t.Fatalf("expected rebase conflict, got %+v", rb)
	}
	res, err := mgr.Operate(t.Context(), detachedDir, OperationRequest{Kind: "restore", ConflictSide: "theirs", Paths: []string{"shared.txt"}})
	testutil.FailErr(t, "restore --theirs during detached rebase", err)
	if res.Status != "completed" {
		t.Fatalf("restore --theirs = %+v", res)
	}
	addRes, err := mgr.Operate(t.Context(), detachedDir, OperationRequest{Kind: "add", Paths: []string{"shared.txt"}})
	testutil.FailErr(t, "add during detached rebase", err)
	if addRes.Status != "completed" {
		t.Fatalf("add = %+v", addRes)
	}
	contRes, err := mgr.Operate(t.Context(), detachedDir, OperationRequest{Kind: "rebase", Action: "continue"})
	testutil.FailErr(t, "detached rebase continue", err)
	if contRes.Status != "completed" || contRes.After.Branch != "" {
		t.Fatalf("detached rebase continue = %+v", contRes)
	}
	if got := readConflictFile(t, detachedDir, "shared.txt"); got != "topic\n" {
		t.Fatalf("shared.txt after detached rebase = %q", got)
	}

	// 2. Changed target branch during review and invalid head-name metadata are refused without altering the repository.
	guardDir := initConflictRepo(t)
	gittest.Run(t, guardDir, "checkout", "-b", "topic")
	writeConflictFile(t, guardDir, "shared.txt", "topic\n")
	gittest.Run(t, guardDir, "commit", "-a", "-m", "Topic")
	gittest.Run(t, guardDir, "checkout", "main")
	writeConflictFile(t, guardDir, "shared.txt", "main\n")
	gittest.Run(t, guardDir, "commit", "-a", "-m", "Main")
	mainOID := strings.TrimSpace(gittest.Run(t, guardDir, "rev-parse", "main"))
	gittest.Run(t, guardDir, "checkout", "topic")

	rb2, err := mgr.Operate(t.Context(), guardDir, OperationRequest{Kind: "rebase", Ref: "main"})
	testutil.FailErr(t, "branch rebase conflict", err)
	if rb2.Status != "conflicts" {
		t.Fatalf("expected branch rebase conflict, got %+v", rb2)
	}
	_, err = mgr.Operate(t.Context(), guardDir, OperationRequest{Kind: "restore", ConflictSide: "theirs", Paths: []string{"shared.txt"}})
	testutil.FailErr(t, "restore --theirs", err)
	_, err = mgr.Operate(t.Context(), guardDir, OperationRequest{Kind: "add", Paths: []string{"shared.txt"}})
	testutil.FailErr(t, "add", err)

	// Moving refs/heads/topic during Review must trigger repository_changed_during_review without finishing the rebase.
	_, err = mgr.Operate(t.Context(), guardDir, OperationRequest{
		Kind:   "rebase",
		Action: "continue",
		Review: func(context.Context, []RestoreFile) error {
			gittest.Run(t, guardDir, "update-ref", "refs/heads/topic", mainOID)
			return nil
		},
	})
	assertPrecondition(t, err, "repository_changed_during_review")
	if _, statErr := os.Stat(filepath.Join(guardDir, ".git", "rebase-merge")); statErr != nil {
		t.Fatalf("rebase-merge removed despite review race refusal: %v", statErr)
	}

	// Invalid rebase-merge/head-name metadata is refused before any mutation.
	testutil.FailErr(t, "corrupt head-name", os.WriteFile(filepath.Join(guardDir, ".git", "rebase-merge", "head-name"), []byte("../escape\n"), 0o644))
	_, err = mgr.Operate(t.Context(), guardDir, OperationRequest{Kind: "rebase", Action: "continue"})
	assertPrecondition(t, err, "invalid_rebase_head")
	if _, statErr := os.Stat(filepath.Join(guardDir, ".git", "rebase-merge")); statErr != nil {
		t.Fatalf("rebase-merge altered on invalid_rebase_head: %v", statErr)
	}

	// Controlled change to head-name between scratch copy and bindRebaseHeadRef must fail validation
	// because p.inputs binds the snapshot digest rather than rereading the mutated live file.
	testutil.FailErr(t, "restore valid head-name", os.WriteFile(filepath.Join(guardDir, ".git", "rebase-merge", "head-name"), []byte("refs/heads/topic\n"), 0o644))
	repo, ok := gitrepo.Discover(guardDir)
	if !ok {
		t.Fatal("expected git repo")
	}
	scratchRoot := t.TempDir()
	scratchRepo := filepath.Join(scratchRoot, "repository")
	testutil.FailErr(t, "mkdir scratch rebase-merge", os.MkdirAll(filepath.Join(scratchRepo, ".git", "rebase-merge"), 0o700))
	prep := &preparedOperation{
		operationPlan: operationPlan{
			request: OperationRequest{Kind: "rebase", Action: "continue"},
			refs:    map[string]string{},
		},
		scratch: scratchRoot,
		inputs:  map[string]RestoreContent{},
	}
	prep.result.Before, prep.status, err = readRepositoryStateAndStatus(t.Context(), repo.Root)
	testutil.FailErr(t, "read state", err)
	liveHeadName := filepath.Join(repo.GitDir, "rebase-merge", "head-name")
	testutil.FailErr(t, "copy head-name to scratch", prep.copyFile(liveHeadName, filepath.Join(scratchRepo, ".git", "rebase-merge", "head-name")))
	// Mutate live head-name AFTER copy and BEFORE bindRebaseHeadRef.
	testutil.FailErr(t, "mutate live head-name", os.WriteFile(liveHeadName, []byte("refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "bindRebaseHeadRef", prep.bindRebaseHeadRef(t.Context(), repo, scratchRepo))
	if prep.refs["refs/heads/topic"] == "" {
		t.Fatal("expected refs/heads/topic to be pinned from copied snapshot")
	}
	assertPrecondition(t, prep.validate(t.Context(), repo), "repository_changed_during_review")
}
