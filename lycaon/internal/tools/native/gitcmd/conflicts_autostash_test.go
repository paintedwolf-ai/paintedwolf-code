package gitcmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

type repoSnapshot struct {
	branch         string
	status         string
	unmerged       string
	stashCount     int
	mergeHead      bool
	mergeAutostash bool
}

func snapshotRepo(t *testing.T, dir string) repoSnapshot {
	t.Helper()
	run := func(args ...string) string {
		out, code, err := gitexec.Run(t.Context(), dir, args, gitexec.Opts{})
		testutil.FailErr(t, "git "+strings.Join(args, " "), err)
		if code != 0 {
			t.Fatalf("git %v exited %d: %s", args, code, out)
		}
		return string(out)
	}
	stashOut := strings.TrimSpace(run("stash", "list"))
	stashCount := 0
	if stashOut != "" {
		stashCount = len(strings.Split(stashOut, "\n"))
	}
	_, mhErr := os.Stat(filepath.Join(dir, ".git", "MERGE_HEAD"))
	_, maErr := os.Stat(filepath.Join(dir, ".git", "MERGE_AUTOSTASH"))
	return repoSnapshot{
		branch:         strings.TrimSpace(run("rev-parse", "--abbrev-ref", "HEAD")),
		status:         run("status", "--porcelain=v1"),
		unmerged:       run("ls-files", "-u"),
		stashCount:     stashCount,
		mergeHead:      mhErr == nil,
		mergeAutostash: maErr == nil,
	}
}

func runBundledGit(t *testing.T, dir string, args ...string) (int, string) {
	t.Helper()
	out, code, err := gitexec.Run(t.Context(), dir, args, gitexec.Opts{})
	testutil.FailErr(t, "bundled git "+strings.Join(args, " "), err)
	return code, string(out)
}

func setupConflictPair(t *testing.T, prepare func(h *harness, oracle string)) (*harness, string) {
	t.Helper()
	h := newHarness(t)
	h.git("reset", "--hard", "HEAD")
	h.git("clean", "-fd")

	oracle := t.TempDir()
	_, _ = runBundledGit(t, oracle, "clone", "--quiet", h.root, ".")
	_, _ = runBundledGit(t, oracle, "config", "user.name", "Test")
	_, _ = runBundledGit(t, oracle, "config", "user.email", "test@example.com")
	prepare(h, oracle)
	return h, oracle
}

func writeBoth(t *testing.T, h *harness, oracle, rel, body string) {
	t.Helper()
	h.write(rel, body)
	full := filepath.Join(oracle, filepath.FromSlash(rel))
	testutil.FailErr(t, "mkdir oracle", os.MkdirAll(filepath.Dir(full), 0o755))
	testutil.FailErr(t, "write oracle "+rel, os.WriteFile(full, []byte(body), 0o644))
}

func readBoth(t *testing.T, h *harness, oracle, rel string) (string, string) {
	t.Helper()
	a, err := os.ReadFile(filepath.Join(h.root, filepath.FromSlash(rel)))
	testutil.FailErr(t, "read harness "+rel, err)
	b, err := os.ReadFile(filepath.Join(oracle, filepath.FromSlash(rel)))
	testutil.FailErr(t, "read oracle "+rel, err)
	return string(a), string(b)
}

func TestConflictSideCheckoutRestoreAndRebaseDifferential(t *testing.T) {
	t.Parallel()
	h, oracle := setupConflictPair(t, func(h *harness, oracle string) {
		writeBoth(t, h, oracle, "a.txt", "base-a\n")
		writeBoth(t, h, oracle, "dir/with space.txt", "base-space\n")
		writeBoth(t, h, oracle, "dm.txt", "base-dm\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "base")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "base")

		h.git("checkout", "-q", "-b", "side")
		_, _ = runBundledGit(t, oracle, "checkout", "-q", "-b", "side")
		writeBoth(t, h, oracle, "a.txt", "side-a\n")
		writeBoth(t, h, oracle, "dir/with space.txt", "side-space\n")
		testutil.FailErr(t, "rm harness dm", os.Remove(filepath.Join(h.root, "dm.txt")))
		testutil.FailErr(t, "rm oracle dm", os.Remove(filepath.Join(oracle, "dm.txt")))
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "side")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "side")

		h.git("checkout", "-q", "main")
		_, _ = runBundledGit(t, oracle, "checkout", "-q", "main")
		writeBoth(t, h, oracle, "a.txt", "main-a\n")
		writeBoth(t, h, oracle, "dir/with space.txt", "main-space\n")
		writeBoth(t, h, oracle, "dm.txt", "main-dm\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "main")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "main")
	})

	// Incompatible combinations are refused before execution.
	for _, argv := range [][]string{
		{"git", "restore", "--ours", "--theirs", "--", "a.txt"},
		{"git", "restore", "--ours", "--source=HEAD", "--", "a.txt"},
		{"git", "restore", "--theirs", "--staged", "--", "a.txt"},
		{"git", "checkout", "--ours", "--theirs", "--", "a.txt"},
		{"git", "checkout", "--ours", "-b", "other", "--", "a.txt"},
		{"git", "checkout", "--ours", "--detach", "--", "a.txt"},
		{"git", "checkout", "--ours", "HEAD", "--", "a.txt"},
		{"git", "checkout", "--ours", "--"},
	} {
		h.exec(argv...).refused(t, strings.Join(argv, " "), "COMMAND_OPERAND_INVALID")
	}

	// Start merge conflict in both repos.
	mr := h.exec("git", "merge", "side")
	oracleCode, _ := runBundledGit(t, oracle, "merge", "side")
	if mr.err != nil || mr.result.Status != oracleCode || oracleCode != 1 {
		t.Fatalf("merge conflict mismatch: got status=%d err=%v, oracle=%d", mr.result.Status, mr.err, oracleCode)
	}

	// 1. git checkout --ours -- multiple paths including spaces.
	r := h.exec("git", "checkout", "--ours", "--", "a.txt", "dir/with space.txt")
	oracleCode, _ = runBundledGit(t, oracle, "checkout", "--ours", "--", "a.txt", "dir/with space.txt")
	if r.err != nil || r.result.Status != oracleCode || oracleCode != 0 {
		t.Fatalf("checkout --ours mismatch: got=%+v err=%v stderr=%q oracle=%d", r.result, r.err, r.stderr, oracleCode)
	}
	for _, rel := range []string{"a.txt", "dir/with space.txt"} {
		got, want := readBoth(t, h, oracle, rel)
		if got != want {
			t.Fatalf("checkout --ours %s: got %q, want %q", rel, got, want)
		}
	}
	if got, want := snapshotRepo(t, h.root), snapshotRepo(t, oracle); got != want {
		t.Fatalf("snapshot after checkout --ours:\ngot:  %+v\nwant: %+v", got, want)
	}

	// 2. git restore --theirs --worktree -- multiple paths including spaces.
	r = h.exec("git", "restore", "--theirs", "--worktree", "--", "a.txt", "dir/with space.txt")
	oracleCode, _ = runBundledGit(t, oracle, "restore", "--theirs", "--worktree", "--", "a.txt", "dir/with space.txt")
	if r.err != nil || r.result.Status != oracleCode || oracleCode != 0 {
		t.Fatalf("restore --theirs mismatch: got=%+v err=%v stderr=%q oracle=%d", r.result, r.err, r.stderr, oracleCode)
	}
	for _, rel := range []string{"a.txt", "dir/with space.txt"} {
		got, want := readBoth(t, h, oracle, rel)
		if got != want {
			t.Fatalf("restore --theirs %s: got %q, want %q", rel, got, want)
		}
	}
	if got, want := snapshotRepo(t, h.root), snapshotRepo(t, oracle); got != want {
		t.Fatalf("snapshot after restore --theirs:\ngot:  %+v\nwant: %+v", got, want)
	}

	// 3. Delete/modify missing stage 3: compare checkout vs restore against bundled Git.
	r = h.exec("git", "checkout", "--theirs", "--", "dm.txt")
	oracleCode, _ = runBundledGit(t, oracle, "checkout", "--theirs", "--", "dm.txt")
	if r.err != nil || r.result.Status != oracleCode || oracleCode != 1 {
		t.Fatalf("checkout missing stage: got status=%d err=%v stderr=%q oracle=%d", r.result.Status, r.err, r.stderr, oracleCode)
	}
	r = h.exec("git", "restore", "--theirs", "--worktree", "--", "dm.txt")
	oracleCode, _ = runBundledGit(t, oracle, "restore", "--theirs", "--worktree", "--", "dm.txt")
	if r.err != nil || r.result.Status != oracleCode || oracleCode != 0 {
		t.Fatalf("restore missing stage: got status=%d err=%v stderr=%q oracle=%d", r.result.Status, r.err, r.stderr, oracleCode)
	}

	// 4. Checkout --ours without "--" works and keeps index unresolved until explicit git add.
	r = h.exec("git", "checkout", "--ours", "a.txt")
	oracleCode, _ = runBundledGit(t, oracle, "checkout", "--ours", "a.txt")
	if r.err != nil || r.result.Status != oracleCode || oracleCode != 0 {
		t.Fatalf("checkout --ours without --: got status=%d err=%v oracle=%d", r.result.Status, r.err, oracleCode)
	}
	if got, want := snapshotRepo(t, h.root), snapshotRepo(t, oracle); got != want {
		t.Fatalf("snapshot after checkout --ours a.txt:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Abort merge and test rebase-side semantics (during rebase, stage 2 = upstream/main, stage 3 = replayed commit).
	if ab := h.exec("git", "merge", "--abort"); ab.err != nil || ab.result.Status != 0 {
		t.Fatalf("merge --abort: %+v %v", ab.result, ab.err)
	}
	_, _ = runBundledGit(t, oracle, "merge", "--abort")

	h.git("checkout", "-q", "side")
	_, _ = runBundledGit(t, oracle, "checkout", "-q", "side")
	rb := h.exec("git", "rebase", "main")
	oracleCode, _ = runBundledGit(t, oracle, "rebase", "main")
	if rb.err != nil || rb.result.Status != oracleCode || oracleCode != 1 {
		t.Fatalf("rebase conflict mismatch: got status=%d err=%v oracle=%d", rb.result.Status, rb.err, oracleCode)
	}
	// In rebase, --ours selects upstream (main-a) and --theirs selects the replayed commit (side-a).
	r = h.exec("git", "checkout", "--ours", "--", "a.txt")
	oracleCode, _ = runBundledGit(t, oracle, "checkout", "--ours", "--", "a.txt")
	if r.err != nil || r.result.Status != oracleCode {
		t.Fatalf("rebase checkout --ours: got=%+v err=%v oracle=%d", r.result, r.err, oracleCode)
	}
	gotA, wantA := readBoth(t, h, oracle, "a.txt")
	if gotA != "main-a\n" || gotA != wantA {
		t.Fatalf("rebase --ours a.txt: got %q, oracle %q, want main-a", gotA, wantA)
	}
	r = h.exec("git", "restore", "--theirs", "--worktree", "--", "a.txt")
	oracleCode, _ = runBundledGit(t, oracle, "restore", "--theirs", "--worktree", "--", "a.txt")
	if r.err != nil || r.result.Status != oracleCode {
		t.Fatalf("rebase restore --theirs: got=%+v err=%v oracle=%d", r.result, r.err, oracleCode)
	}
	gotA, wantA = readBoth(t, h, oracle, "a.txt")
	if gotA != "side-a\n" || gotA != wantA {
		t.Fatalf("rebase --theirs a.txt: got %q, oracle %q, want side-a", gotA, wantA)
	}
	if r := h.exec("git", "add", "a.txt", "dir/with space.txt"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("add resolved rebase paths: %+v %v %s", r.result, r.err, r.stderr)
	}
	// Fixture-only step: remove the synthetic modify/delete path directly so rebase --continue can be exercised.
	h.git("rm", "-q", "dm.txt")
	if r := h.exec("git", "rebase", "--continue"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("rebase --continue: %+v %v %s", r.result, r.err, r.stderr)
	}
}

func TestMergeAutostashAuthorizationAndStashPopPrecondition(t *testing.T) {
	t.Parallel()
	h, oracle := setupConflictPair(t, func(h *harness, oracle string) {
		writeBoth(t, h, oracle, "shared.txt", "base\n")
		writeBoth(t, h, oracle, "local.txt", "base-local\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "base")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "base")

		h.git("checkout", "-q", "-b", "feature")
		_, _ = runBundledGit(t, oracle, "checkout", "-q", "-b", "feature")
		writeBoth(t, h, oracle, "shared.txt", "feature\n")
		writeBoth(t, h, oracle, "local.txt", "feature-local\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "feature")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "feature")

		h.git("checkout", "-q", "main")
		_, _ = runBundledGit(t, oracle, "checkout", "-q", "main")
	})

	// Incompatible autostash flag combinations are refused.
	for _, argv := range [][]string{
		{"git", "merge", "--autostash", "--no-autostash", "feature"},
		{"git", "merge", "--continue", "--autostash"},
		{"git", "merge", "--abort", "--no-autostash"},
	} {
		h.exec(argv...).refused(t, strings.Join(argv, " "), "COMMAND_OPERAND_INVALID")
	}

	// --no-autostash fails cleanly when dirty worktree conflicts with merge.
	writeBoth(t, h, oracle, "shared.txt", "dirty-shared\n")
	noAS := h.exec("git", "merge", "--no-autostash", "feature")
	oracleCode, _ := runBundledGit(t, oracle, "merge", "--no-autostash", "feature")
	if noAS.err != nil || noAS.result.Status == 0 || oracleCode == 0 {
		t.Fatalf("--no-autostash expected failure: got=%+v err=%v oracle=%d", noAS.result, noAS.err, oracleCode)
	}
	if got, want := snapshotRepo(t, h.root), snapshotRepo(t, oracle); got != want {
		t.Fatalf("snapshot after --no-autostash:\ngot:  %+v\nwant: %+v", got, want)
	}
	h.git("checkout", "--", "shared.txt")
	_, _ = runBundledGit(t, oracle, "checkout", "--", "shared.txt")

	// Authorization: denying FileChangeReview blocks merge --autostash before any mutation.
	// Also keep a pre-existing regular stash in refs/stash to verify it survives intact.
	h.write("stash-keep.txt", "pre-existing-stash-body\n")
	h.git("stash", "push", "-u", "-m", "regular-stash")
	preStashOID := strings.TrimSpace(h.git("rev-parse", "refs/stash"))
	writeBoth(t, h, oracle, "stash-keep.txt", "pre-existing-stash-body\n")
	testutil.FailErr(t, "rm harness stash-keep", os.Remove(filepath.Join(h.root, "stash-keep.txt")))
	_, _ = runBundledGit(t, oracle, "stash", "push", "-u", "-m", "regular-stash")

	writeBoth(t, h, oracle, "local.txt", "dirty-local\n")
	denied := &toolrejection.ToolReject{Code: "FILE_CHANGE_DENIED", Data: map[string]any{"reason": "review_denied"}}
	h.tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return denied }
	blocked := h.exec("git", "merge", "--autostash", "--no-ff", "-m", "Merge feature", "feature")
	if reject := toolrejection.AsToolReject(blocked.err); reject == nil || reject.Code != "FILE_CHANGE_DENIED" || blocked.result.EffectCertainty != toolcontract.NoEffect {
		t.Fatalf("expected review denial with NoEffect, got %+v err=%v", blocked.result, blocked.err)
	}
	h.tc.Files.FileChangeReview = nil

	// Reapply conflict: merge lands, autostash saved in refs/stash above pre-existing stash, local.txt unmerged.
	headBeforeReapply := strings.TrimSpace(h.git("rev-parse", "HEAD"))
	reapply := h.exec("git", "merge", "--autostash", "--no-ff", "-m", "Merge feature", "feature")
	oracleCode, _ = runBundledGit(t, oracle, "merge", "--autostash", "--no-ff", "-m", "Merge feature", "feature")
	if reapply.err != nil || reapply.result.Status != oracleCode || reapply.result.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("merge --autostash reapply conflict: %+v err=%v stderr=%q oracle=%d", reapply.result, reapply.err, reapply.stderr, oracleCode)
	}
	if headAfterReapply := strings.TrimSpace(h.git("rev-parse", "HEAD")); headAfterReapply == headBeforeReapply {
		t.Fatalf("expected merge commit to advance HEAD past %s", headBeforeReapply)
	}
	if got, want := snapshotRepo(t, h.root), snapshotRepo(t, oracle); got != want {
		t.Fatalf("snapshot after autostash reapply conflict:\ngot:  %+v\nwant: %+v", got, want)
	}
	for _, wantDiag := range []string{"Merge made by", "resulted in conflicts", "git stash"} {
		if !strings.Contains(reapply.stderr, wantDiag) {
			t.Fatalf("missing %q in reapply conflict diagnostics: %q", wantDiag, reapply.stderr)
		}
	}
	if status := h.exec("git", "status", "--porcelain=v1"); status.err != nil || status.result.Status != 0 || !strings.Contains(status.stdout, "UU local.txt") {
		t.Fatalf("expected unresolved local.txt in git status, got %+v err=%v out=%q", status.result, status.err, status.stdout)
	}
	autoStashOID := strings.TrimSpace(h.git("rev-parse", "stash@{0}"))
	if autoStashOID == "" || autoStashOID == preStashOID {
		t.Fatalf("autostash OID = %q, want distinct from pre-existing %q", autoStashOID, preStashOID)
	}
	if gotPre := strings.TrimSpace(h.git("rev-parse", "stash@{1}")); gotPre != preStashOID {
		t.Fatalf("pre-existing stash@{1} = %q, want %q", gotPre, preStashOID)
	}
	if gotBody := h.git("show", preStashOID+"^3:stash-keep.txt"); gotBody != "pre-existing-stash-body\n" {
		t.Fatalf("pre-existing stash body = %q", gotBody)
	}

	// Observed stash-pop precondition on unresolved entries must remain enforced and identify recovery state.
	popBlocked := h.exec("git", "stash", "pop")
	reject := toolrejection.AsToolReject(popBlocked.err)
	if reject == nil || reject.Code != "GIT_OPERATION_PRECONDITION" {
		t.Fatalf("expected GIT_OPERATION_PRECONDITION on stash pop, got %+v err=%v", popBlocked.result, popBlocked.err)
	}
	if reject.Data["reason"] != "unresolved_conflicts" || reject.Data["path"] != "local.txt" {
		t.Fatalf("stash pop precondition data = %+v, want reason=unresolved_conflicts path=local.txt", reject.Data)
	}
	if gotTop := strings.TrimSpace(h.git("rev-parse", "stash@{0}")); gotTop != autoStashOID {
		t.Fatalf("stash@{0} changed after refused pop: %q vs %q", gotTop, autoStashOID)
	}

	// Resolve with restore --ours --worktree, stage with add, then drop only the retained autostash.
	if r := h.exec("git", "restore", "--ours", "--worktree", "--", "local.txt"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("restore --ours local.txt: %+v %v %s", r.result, r.err, r.stderr)
	}
	if r := h.exec("git", "add", "local.txt"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("add local.txt: %+v %v %s", r.result, r.err, r.stderr)
	}
	if r := h.exec("git", "stash", "drop"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("stash drop: %+v %v %s", r.result, r.err, r.stderr)
	}
	if gotRemaining := strings.TrimSpace(h.git("rev-parse", "refs/stash")); gotRemaining != preStashOID {
		t.Fatalf("pre-existing regular stash after dropping autostash = %q, want %q", gotRemaining, preStashOID)
	}
}

func TestMergeAutostashConflictContinueAndAbortDifferential(t *testing.T) {
	t.Parallel()
	h, oracle := setupConflictPair(t, func(h *harness, oracle string) {
		writeBoth(t, h, oracle, "shared.txt", "base\n")
		writeBoth(t, h, oracle, "local.txt", "base-local\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "base")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "base")

		h.git("checkout", "-q", "-b", "feature")
		_, _ = runBundledGit(t, oracle, "checkout", "-q", "-b", "feature")
		writeBoth(t, h, oracle, "shared.txt", "feature\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "feature")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "feature")

		h.git("checkout", "-q", "main")
		_, _ = runBundledGit(t, oracle, "checkout", "-q", "main")
		writeBoth(t, h, oracle, "shared.txt", "main\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "main")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "main")
	})

	// 1. Dirty start (staged + unstaged) -> merge --autostash hits merge conflict -> abort restores work.
	writeBoth(t, h, oracle, "local.txt", "staged-local\n")
	h.git("add", "local.txt")
	_, _ = runBundledGit(t, oracle, "add", "local.txt")
	writeBoth(t, h, oracle, "local.txt", "unstaged-local\n")

	mr := h.exec("git", "merge", "--autostash", "feature")
	oracleCode, _ := runBundledGit(t, oracle, "merge", "--autostash", "feature")
	if mr.err != nil || mr.result.Status != oracleCode || oracleCode != 1 {
		t.Fatalf("merge --autostash conflict: got=%+v err=%v oracle=%d", mr.result, mr.err, oracleCode)
	}
	if got, want := snapshotRepo(t, h.root), snapshotRepo(t, oracle); got != want {
		t.Fatalf("snapshot after merge --autostash conflict:\ngot:  %+v\nwant: %+v", got, want)
	}

	// Retry merge while merge is active must be refused (never start a second merge or apply stash twice).
	retry := h.exec("git", "merge", "--autostash", "feature")
	reject := toolrejection.AsToolReject(retry.err)
	if reject == nil || reject.Code != "GIT_OPERATION_PRECONDITION" || reject.Data["reason"] != "merge_in_progress" {
		t.Fatalf("expected merge_in_progress refusal, got %+v err=%v", retry.result, retry.err)
	}

	// Abort restores autostash worktree changes and matches bundled Git.
	ab := h.exec("git", "merge", "--abort")
	oracleCode, _ = runBundledGit(t, oracle, "merge", "--abort")
	if ab.err != nil || ab.result.Status != oracleCode || oracleCode != 0 {
		t.Fatalf("merge --abort: got=%+v err=%v stderr=%q oracle=%d", ab.result, ab.err, ab.stderr, oracleCode)
	}
	if got, want := snapshotRepo(t, h.root), snapshotRepo(t, oracle); got != want {
		t.Fatalf("snapshot after merge --abort:\ngot:  %+v\nwant: %+v", got, want)
	}
	gotLocal, wantLocal := readBoth(t, h, oracle, "local.txt")
	if gotLocal != "unstaged-local\n" || gotLocal != wantLocal {
		t.Fatalf("local.txt after abort: got %q, oracle %q", gotLocal, wantLocal)
	}

	// 2. Restart merge --autostash -> resolve via checkout --theirs + add -> merge --continue reapplies autostash.
	mr2 := h.exec("git", "merge", "--autostash", "feature")
	_, _ = runBundledGit(t, oracle, "merge", "--autostash", "feature")
	if mr2.err != nil || mr2.result.Status != 1 {
		t.Fatalf("second merge --autostash: %+v err=%v", mr2.result, mr2.err)
	}
	if r := h.exec("git", "checkout", "--theirs", "--", "shared.txt"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("checkout --theirs: %+v %v %s", r.result, r.err, r.stderr)
	}
	_, _ = runBundledGit(t, oracle, "checkout", "--theirs", "--", "shared.txt")
	if r := h.exec("git", "add", "shared.txt"); r.err != nil || r.result.Status != 0 {
		t.Fatalf("add shared.txt: %+v %v %s", r.result, r.err, r.stderr)
	}
	_, _ = runBundledGit(t, oracle, "add", "shared.txt")

	cont := h.exec("git", "merge", "--continue")
	oracleCode, _ = runBundledGit(t, oracle, "commit", "--no-edit")
	if cont.err != nil || cont.result.Status != oracleCode || oracleCode != 0 {
		t.Fatalf("merge --continue: got=%+v err=%v stderr=%q oracle=%d", cont.result, cont.err, cont.stderr, oracleCode)
	}
	if got, want := snapshotRepo(t, h.root), snapshotRepo(t, oracle); got != want {
		t.Fatalf("snapshot after merge --continue:\ngot:  %+v\nwant: %+v", got, want)
	}
	gotShared, wantShared := readBoth(t, h, oracle, "shared.txt")
	if gotShared != "feature\n" || gotShared != wantShared {
		t.Fatalf("shared.txt after continue: got %q, oracle %q", gotShared, wantShared)
	}
	gotLocal, wantLocal = readBoth(t, h, oracle, "local.txt")
	if gotLocal != "unstaged-local\n" || gotLocal != wantLocal {
		t.Fatalf("local.txt after continue: got %q, oracle %q", gotLocal, wantLocal)
	}

	// Retry continue after completion is refused (never applies stash twice).
	retryCont := h.exec("git", "merge", "--continue")
	reject = toolrejection.AsToolReject(retryCont.err)
	if reject == nil || reject.Code != "GIT_OPERATION_PRECONDITION" || reject.Data["reason"] != "no_merge_in_progress" {
		t.Fatalf("expected no_merge_in_progress refusal, got %+v err=%v", retryCont.result, retryCont.err)
	}
}

func TestMergeAutostashInterruptedMarkerBeforeMergeHead(t *testing.T) {
	t.Parallel()
	h, oracle := setupConflictPair(t, func(h *harness, oracle string) {
		writeBoth(t, h, oracle, "shared.txt", "base\n")
		writeBoth(t, h, oracle, "local.txt", "base-local\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "base")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "base")

		h.git("checkout", "-q", "-b", "feature")
		_, _ = runBundledGit(t, oracle, "checkout", "-q", "-b", "feature")
		writeBoth(t, h, oracle, "shared.txt", "feature\n")
		h.git("add", "-A")
		h.git("commit", "-q", "-m", "feature")
		_, _ = runBundledGit(t, oracle, "add", "-A")
		_, _ = runBundledGit(t, oracle, "commit", "-q", "-m", "feature")

		h.git("checkout", "-q", "main")
		_, _ = runBundledGit(t, oracle, "checkout", "-q", "main")
	})

	// Interrupted merge with MERGE_AUTOSTASH present before MERGE_HEAD exists:
	// compare with bundled git merge --abort, prove repeated merge/abort attempts preserve MERGE_AUTOSTASH
	// and pre-existing refs/stash, and verify the precondition reports the exact recovery OID.
	h.write("stash-keep.txt", "surviving-regular-stash\n")
	h.git("stash", "push", "-u", "-m", "regular-stash")
	preStashOID := strings.TrimSpace(h.git("rev-parse", "refs/stash"))
	h.write("local.txt", "interrupted-cli-work\n")
	autoStashOID := strings.TrimSpace(h.git("stash", "create", "autostash"))
	h.git("checkout", "--", "local.txt")
	testutil.FailErr(t, "write MERGE_AUTOSTASH", os.WriteFile(filepath.Join(h.root, ".git", "MERGE_AUTOSTASH"), []byte(autoStashOID+"\n"), 0o644))

	writeBoth(t, h, oracle, "local.txt", "interrupted-cli-work\n")
	h.git("checkout", "--", "local.txt")
	_, oracleAutoOut := runBundledGit(t, oracle, "stash", "create", "autostash")
	oracleAutoOID := strings.TrimSpace(oracleAutoOut)
	_, _ = runBundledGit(t, oracle, "checkout", "--", "local.txt")
	testutil.FailErr(t, "write oracle MERGE_AUTOSTASH", os.WriteFile(filepath.Join(oracle, ".git", "MERGE_AUTOSTASH"), []byte(oracleAutoOID+"\n"), 0o644))

	oracleCode, oracleOut := runBundledGit(t, oracle, "merge", "--abort")
	if oracleCode == 0 || !strings.Contains(oracleOut, "MERGE_HEAD") {
		t.Fatalf("bundled merge --abort without MERGE_HEAD = code %d out %q", oracleCode, oracleOut)
	}
	for _, argv := range [][]string{
		{"git", "merge", "--autostash", "feature"},
		{"git", "merge", "feature"},
		{"git", "merge", "--abort"},
		{"git", "merge", "--abort"},
	} {
		res := h.exec(argv...)
		reject := toolrejection.AsToolReject(res.err)
		if reject == nil || reject.Code != "GIT_OPERATION_PRECONDITION" || reject.Data["reason"] != "merge_autostash_in_progress" || reject.Data["git_autostash_oid"] != autoStashOID || reject.Data["path"] != "" {
			t.Fatalf("%v: expected merge_autostash_in_progress git_autostash_oid=%s path=\"\", got %+v err=%v", argv, autoStashOID, res.result, res.err)
		}
	}
	if raw, err := os.ReadFile(filepath.Join(h.root, ".git", "MERGE_AUTOSTASH")); err != nil || strings.TrimSpace(string(raw)) != autoStashOID {
		t.Fatalf("MERGE_AUTOSTASH changed after refused commands: %q err=%v", strings.TrimSpace(string(raw)), err)
	}
	if gotPre := strings.TrimSpace(h.git("rev-parse", "refs/stash")); gotPre != preStashOID {
		t.Fatalf("pre-existing regular stash = %q, want %q", gotPre, preStashOID)
	}
	if gotBody := h.git("show", preStashOID+"^3:stash-keep.txt"); gotBody != "surviving-regular-stash\n" {
		t.Fatalf("pre-existing stash content = %q", gotBody)
	}
	// Caller can inspect the reported recovery OID and explicitly apply it without touching refs/stash.
	if show := h.exec("git", "show", autoStashOID+":local.txt"); show.err != nil || show.result.Status != 0 || show.stdout != "interrupted-cli-work\n" {
		t.Fatalf("inspect MERGE_AUTOSTASH via git show: %+v err=%v out=%q", show.result, show.err, show.stdout)
	}
	if apply := h.exec("git", "stash", "apply", autoStashOID); apply.err != nil || apply.result.Status != 0 {
		t.Fatalf("apply MERGE_AUTOSTASH OID: %+v err=%v stderr=%q", apply.result, apply.err, apply.stderr)
	}
	if raw, err := os.ReadFile(filepath.Join(h.root, "local.txt")); err != nil || string(raw) != "interrupted-cli-work\n" {
		t.Fatalf("recovered local.txt = %q err=%v", raw, err)
	}
	if gotPre := strings.TrimSpace(h.git("rev-parse", "refs/stash")); gotPre != preStashOID {
		t.Fatalf("pre-existing regular stash after apply = %q, want %q", gotPre, preStashOID)
	}

	// Malformed, missing-object, and ordinary-commit MERGE_AUTOSTASH markers are refused safely
	// as merge_autostash_invalid without emitting git_autostash_oid or echoing raw marker bytes.
	headOID := strings.TrimSpace(h.git("rev-parse", "HEAD"))
	for _, marker := range []string{"not-a-valid-oid\n", strings.Repeat("b", 40) + "\n", headOID + "\n"} {
		testutil.FailErr(t, "write unusable MERGE_AUTOSTASH", os.WriteFile(filepath.Join(h.root, ".git", "MERGE_AUTOSTASH"), []byte(marker), 0o644))
		bad := h.exec("git", "merge", "--autostash", "feature")
		reject := toolrejection.AsToolReject(bad.err)
		if reject == nil || reject.Code != "GIT_OPERATION_PRECONDITION" || reject.Data["reason"] != "merge_autostash_invalid" || reject.Data["path"] != "" || reject.Data["git_autostash_invalid"] != true {
			t.Fatalf("unusable MERGE_AUTOSTASH (%q) refusal = %+v err=%v", strings.TrimSpace(marker), bad.result, bad.err)
		}
		if _, hasOID := reject.Data["git_autostash_oid"]; hasOID {
			t.Fatalf("unusable MERGE_AUTOSTASH (%q) should not emit git_autostash_oid: %+v", strings.TrimSpace(marker), reject.Data)
		}
	}
}

type stubOperateBackend struct {
	Backend
	fn func(ctx context.Context, root string, req git.OperationRequest) (git.OperationResult, error)
}

func (b stubOperateBackend) Operate(ctx context.Context, root string, req git.OperationRequest) (git.OperationResult, error) {
	return b.fn(ctx, root, req)
}

func TestMergeAutostashPostEffectFailureCertainty(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	orig := h.owners.Git

	// 1. Attempted merge whose observed state changed (e.g., MERGE_AUTOSTASH created) before
	// post-apply verification failed must report EffectCompleted, never NoEffect.
	h.owners.Git = stubOperateBackend{
		Backend: orig,
		fn: func(_ context.Context, _ string, _ git.OperationRequest) (git.OperationResult, error) {
			return git.OperationResult{
				Available:     true,
				Status:        "failed",
				Attempted:     true,
				ExitCode:      0,
				Before:        git.RepositoryState{Branch: "main", Head: strings.Repeat("1", 40)},
				After:         git.RepositoryState{Branch: "main", Head: strings.Repeat("1", 40), MergeAutostashPresent: true, MergeAutostash: strings.Repeat("2", 40)},
				AfterObserved: true,
				Diagnostics:   "Git state differs from the reviewed result.",
			}, nil
		},
	}
	changed := h.exec("git", "merge", "--autostash", "topic")
	if changed.err != nil || changed.result.Status == 0 || changed.result.EffectCertainty != toolcontract.EffectCompleted {
		t.Fatalf("attempted merge with changed state = %+v err=%v, want non-zero with EffectCompleted", changed.result, changed.err)
	}

	// 2. Attempted merge whose final state could not be observed must report EffectUnknown, never NoEffect.
	h.owners.Git = stubOperateBackend{
		Backend: orig,
		fn: func(_ context.Context, _ string, _ git.OperationRequest) (git.OperationResult, error) {
			return git.OperationResult{
				Available:     true,
				Attempted:     true,
				AfterObserved: false,
			}, errors.New("effect attempted; final Git state unavailable")
		},
	}
	unknown := h.exec("git", "merge", "--autostash", "topic")
	if unknown.result.Status == 0 || unknown.result.EffectCertainty != toolcontract.EffectUnknown {
		t.Fatalf("attempted merge with unknown final state = %+v err=%v, want non-zero with EffectUnknown", unknown.result, unknown.err)
	}
	h.owners.Git = orig
}
