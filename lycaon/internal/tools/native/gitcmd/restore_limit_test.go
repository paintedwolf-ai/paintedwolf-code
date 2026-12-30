package gitcmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestGitRestoreCommandEnforcesDistinctTargetBound(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	seed := func(t *testing.T, count int, subdir string, stageDirty bool) (*harness, []string, string) {
		t.Helper()
		h := newHarness(t)
		paths := make([]string, 0, count)
		for i := 1; i <= count; i++ {
			rel := fmt.Sprintf("f%02d.txt", i)
			if subdir != "" {
				rel = filepath.Join(subdir, rel)
			}
			h.write(rel, fmt.Sprintf("base-%02d\n", i))
			paths = append(paths, filepath.ToSlash(rel))
		}
		h.write("keep.txt", "keep-base\n")
		if res := h.exec(append([]string{"git", "add", "keep.txt"}, paths...)...); res.err != nil || res.result.Status != 0 {
			t.Fatalf("git add base failed: status=%d err=%v", res.result.Status, res.err)
		}
		if res := h.exec("git", "commit", "-m", "seed tracked targets"); res.err != nil || res.result.Status != 0 {
			t.Fatalf("git commit base failed: status=%d err=%v", res.result.Status, res.err)
		}
		headSHA := strings.TrimSpace(h.exec("git", "rev-parse", "HEAD").stdout)
		for i, rel := range paths {
			h.write(rel, fmt.Sprintf("dirty-%02d\n", i+1))
		}
		h.write("keep.txt", "keep-dirty\n")
		if stageDirty {
			if res := h.exec(append([]string{"git", "add"}, paths...)...); res.err != nil || res.result.Status != 0 {
				t.Fatalf("git add dirty failed: status=%d err=%v", res.result.Status, res.err)
			}
		}
		return h, paths, headSHA
	}

	assertRejected := func(t *testing.T, h *harness, paths []string, headSHA, stagedBefore string, res run, reviewed int, wantRequested int) {
		t.Helper()
		rej := toolrejection.AsToolReject(res.err)
		if rej == nil {
			t.Fatalf("expected ToolReject, received status=%d err=%v", res.result.Status, res.err)
		}
		if rej.Code != policycode.GitRestoreBulkDenied {
			t.Fatalf("unexpected rejection code %s", rej.Code)
		}
		if rej.Data["max_paths"] != git.DefaultGitRestoreMaxPaths || rej.Data["requested"] != wantRequested {
			t.Fatalf("unexpected bulk denial data: %+v", rej.Data)
		}
		if res.result.EffectCertainty != toolcontract.EffectNone {
			t.Fatalf("expected EffectNone on rejected restore, received %s", res.result.EffectCertainty)
		}
		if reviewed != 0 {
			t.Fatalf("expected zero reviewed changes on rejected restore, received %d", reviewed)
		}
		for i, rel := range paths {
			raw, err := os.ReadFile(filepath.Join(h.root, filepath.FromSlash(rel)))
			if err != nil || string(raw) != fmt.Sprintf("dirty-%02d\n", i+1) {
				t.Fatalf("target %s changed on rejected restore: err=%v body=%q", rel, err, string(raw))
			}
		}
		keep, err := os.ReadFile(filepath.Join(h.root, "keep.txt"))
		if err != nil || string(keep) != "keep-dirty\n" {
			t.Fatalf("unrelated file changed on rejected restore: err=%v body=%q", err, string(keep))
		}
		if gotHead := strings.TrimSpace(h.exec("git", "rev-parse", "HEAD").stdout); gotHead != headSHA {
			t.Fatalf("HEAD changed on rejected restore: %s != %s", gotHead, headSHA)
		}
		if stagedAfter := h.exec("git", "diff", "--cached", "--name-only").stdout; stagedAfter != stagedBefore {
			t.Fatalf("staged index changed on rejected restore: %q != %q", stagedAfter, stagedBefore)
		}
	}

	t.Run("20 explicit targets allowed", func(t *testing.T) {
		h, paths, _ := seed(t, git.DefaultGitRestoreMaxPaths, "", false)
		var reviewed int
		h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed += len(changes)
			return nil
		}
		res := h.exec(append([]string{"git", "restore"}, paths...)...)
		if res.err != nil || res.result.Status != 0 {
			t.Fatalf("20-target restore failed: status=%d err=%v", res.result.Status, res.err)
		}
		if reviewed != git.DefaultGitRestoreMaxPaths {
			t.Fatalf("expected %d reviewed files, received %d", git.DefaultGitRestoreMaxPaths, reviewed)
		}
	})

	t.Run("21 explicit targets rejected", func(t *testing.T) {
		h, paths, headSHA := seed(t, git.DefaultGitRestoreMaxPaths+1, "", false)
		stagedBefore := h.exec("git", "diff", "--cached", "--name-only").stdout
		var reviewed int
		h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed += len(changes)
			return nil
		}
		res := h.exec(append([]string{"git", "restore"}, paths...)...)
		assertRejected(t, h, paths, headSHA, stagedBefore, res, reviewed, git.DefaultGitRestoreMaxPaths+1)
	})

	t.Run("21 directory expanded targets rejected", func(t *testing.T) {
		h, paths, headSHA := seed(t, git.DefaultGitRestoreMaxPaths+1, "bulk", false)
		stagedBefore := h.exec("git", "diff", "--cached", "--name-only").stdout
		var reviewed int
		h.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed += len(changes)
			return nil
		}
		res := h.exec("git", "restore", "bulk")
		assertRejected(t, h, paths, headSHA, stagedBefore, res, reviewed, git.DefaultGitRestoreMaxPaths+1)
	})

	t.Run("duplicate and overlapping targets deduplicate before bound", func(t *testing.T) {
		h20, paths20, _ := seed(t, git.DefaultGitRestoreMaxPaths, "bulk", false)
		var reviewed int
		h20.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed += len(changes)
			return nil
		}
		res := h20.exec("git", "restore", "bulk", paths20[0], paths20[0])
		if res.err != nil || res.result.Status != 0 || reviewed != git.DefaultGitRestoreMaxPaths {
			t.Fatalf("20 distinct overlapping targets failed: status=%d err=%v reviewed=%d", res.result.Status, res.err, reviewed)
		}

		h21, paths21, headSHA := seed(t, git.DefaultGitRestoreMaxPaths+1, "bulk", false)
		stagedBefore := h21.exec("git", "diff", "--cached", "--name-only").stdout
		reviewed = 0
		h21.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed += len(changes)
			return nil
		}
		res = h21.exec("git", "restore", "bulk", paths21[0], paths21[0])
		assertRejected(t, h21, paths21, headSHA, stagedBefore, res, reviewed, git.DefaultGitRestoreMaxPaths+1)
	})

	t.Run("staged and worktree allowed at 20 and rejected at 21", func(t *testing.T) {
		h20, paths20, _ := seed(t, git.DefaultGitRestoreMaxPaths, "", true)
		var reviewed int
		h20.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed += len(changes)
			return nil
		}
		res := h20.exec(append([]string{"git", "restore", "--staged", "--worktree"}, paths20...)...)
		if res.err != nil || res.result.Status != 0 {
			t.Fatalf("20 staged+worktree targets failed: status=%d err=%v", res.result.Status, res.err)
		}
		if reviewed != git.DefaultGitRestoreMaxPaths*2 {
			t.Fatalf("expected %d staged+worktree review entries, received %d", git.DefaultGitRestoreMaxPaths*2, reviewed)
		}

		h21, paths21, headSHA := seed(t, git.DefaultGitRestoreMaxPaths+1, "", true)
		stagedBefore := h21.exec("git", "diff", "--cached", "--name-only").stdout
		reviewed = 0
		h21.tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
			reviewed += len(changes)
			return nil
		}
		res = h21.exec(append([]string{"git", "restore", "--staged", "--worktree"}, paths21...)...)
		assertRejected(t, h21, paths21, headSHA, stagedBefore, res, reviewed, git.DefaultGitRestoreMaxPaths+1)
	})
}
