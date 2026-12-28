package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func seedRestoreLimitRepo(t *testing.T, count int, subdir string, stageDirty bool) (string, []string, string) {
	t.Helper()
	dir := t.TempDir()
	gittest.Init(t, dir)
	paths := make([]string, 0, count)
	for i := 1; i <= count; i++ {
		rel := fmt.Sprintf("f%02d.txt", i)
		if subdir != "" {
			rel = filepath.Join(subdir, rel)
		}
		full := filepath.Join(dir, rel)
		testutil.FailErr(t, "create parent dir", os.MkdirAll(filepath.Dir(full), 0o755))
		testutil.FailErr(t, "seed tracked file", os.WriteFile(full, []byte(fmt.Sprintf("base-%02d\n", i)), 0o644))
		paths = append(paths, filepath.ToSlash(rel))
	}
	testutil.FailErr(t, "seed unrelated file", os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("keep-base\n"), 0o644))
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-m", "Seed tracked files")
	headSHA := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))

	for i, rel := range paths {
		testutil.FailErr(t, "modify tracked file", os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte(fmt.Sprintf("dirty-%02d\n", i+1)), 0o644))
	}
	testutil.FailErr(t, "modify unrelated file", os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("keep-dirty\n"), 0o644))
	if stageDirty {
		gittest.Run(t, dir, append([]string{"add", "--"}, paths...)...)
	}
	return dir, paths, headSHA
}

func TestRestoreTargetLimitEnforcedBeforeReviewAndMutation(t *testing.T) {
	t.Parallel()

	t.Run("20 explicit targets allowed", func(t *testing.T) {
		t.Parallel()
		dir, paths, _ := seedRestoreLimitRepo(t, DefaultGitRestoreMaxPaths, "", false)
		var reviewed int
		err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{
			Paths: paths,
			Review: func(_ context.Context, files []RestoreFile) error {
				reviewed += len(files)
				return nil
			},
		})
		testutil.FailErr(t, "restore 20 explicit targets", err)
		if reviewed != DefaultGitRestoreMaxPaths {
			t.Fatalf("reviewed %d files, expected %d", reviewed, DefaultGitRestoreMaxPaths)
		}
		for i, rel := range paths {
			raw, readErr := os.ReadFile(filepath.Join(dir, rel))
			testutil.FailErr(t, "read restored file", readErr)
			if string(raw) != fmt.Sprintf("base-%02d\n", i+1) {
				t.Fatalf("file %s was not restored: %q", rel, string(raw))
			}
		}
		keep, readErr := os.ReadFile(filepath.Join(dir, "keep.txt"))
		testutil.FailErr(t, "read unrelated file", readErr)
		if string(keep) != "keep-dirty\n" {
			t.Fatalf("unrelated file changed: %q", string(keep))
		}
	})

	t.Run("21 explicit targets rejected without review or mutation", func(t *testing.T) {
		t.Parallel()
		dir, paths, headSHA := seedRestoreLimitRepo(t, DefaultGitRestoreMaxPaths+1, "", false)
		var reviewCalls int
		err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{
			Paths: paths,
			Review: func(_ context.Context, _ []RestoreFile) error {
				reviewCalls++
				return nil
			},
		})
		var limitErr *RestorePathLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("expected RestorePathLimitError, received %v", err)
		}
		if limitErr.Count != DefaultGitRestoreMaxPaths+1 || limitErr.Max != DefaultGitRestoreMaxPaths {
			t.Fatalf("unexpected limit counts: count=%d max=%d", limitErr.Count, limitErr.Max)
		}
		if reviewCalls != 0 {
			t.Fatalf("review ran %d times on rejected restore", reviewCalls)
		}
		for i, rel := range paths {
			raw, readErr := os.ReadFile(filepath.Join(dir, rel))
			testutil.FailErr(t, "read untouched target", readErr)
			if string(raw) != fmt.Sprintf("dirty-%02d\n", i+1) {
				t.Fatalf("target %s mutated on rejected restore: %q", rel, string(raw))
			}
		}
		if gotHead := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD")); gotHead != headSHA {
			t.Fatalf("HEAD changed on rejected restore: %s != %s", gotHead, headSHA)
		}
	})

	t.Run("directory expansion beyond bound rejected even without review callback", func(t *testing.T) {
		t.Parallel()
		dir, paths, headSHA := seedRestoreLimitRepo(t, DefaultGitRestoreMaxPaths+1, "bulk", false)
		err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{
			Paths: []string{"bulk"},
		})
		var limitErr *RestorePathLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("expected RestorePathLimitError for directory expansion, received %v", err)
		}
		if limitErr.Count != DefaultGitRestoreMaxPaths+1 || limitErr.Max != DefaultGitRestoreMaxPaths {
			t.Fatalf("unexpected directory limit counts: count=%d max=%d", limitErr.Count, limitErr.Max)
		}
		for i, rel := range paths {
			raw, readErr := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
			testutil.FailErr(t, "read untouched expanded target", readErr)
			if string(raw) != fmt.Sprintf("dirty-%02d\n", i+1) {
				t.Fatalf("expanded target %s mutated on rejected restore: %q", rel, string(raw))
			}
		}
		if gotHead := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD")); gotHead != headSHA {
			t.Fatalf("HEAD changed on rejected directory restore: %s != %s", gotHead, headSHA)
		}
	})

	t.Run("duplicates and overlapping directory targets count distinct resolved files", func(t *testing.T) {
		t.Parallel()
		dir20, paths20, _ := seedRestoreLimitRepo(t, DefaultGitRestoreMaxPaths, "bulk", false)
		overlapping20 := append([]string{"bulk", paths20[0], paths20[0], "./" + paths20[1]}, paths20...)
		var reviewed int
		err := NewManager().Restore(t.Context(), dir20, GitRestoreOpts{
			Paths: overlapping20,
			Review: func(_ context.Context, files []RestoreFile) error {
				reviewed += len(files)
				return nil
			},
		})
		testutil.FailErr(t, "restore 20 distinct overlapping targets", err)
		if reviewed != DefaultGitRestoreMaxPaths {
			t.Fatalf("reviewed %d files for 20 distinct overlapping targets", reviewed)
		}

		dir21, paths21, _ := seedRestoreLimitRepo(t, DefaultGitRestoreMaxPaths+1, "bulk", false)
		overlapping21 := []string{"bulk", paths21[0], paths21[0]}
		var reviewCalls int
		err = NewManager().Restore(t.Context(), dir21, GitRestoreOpts{
			Paths: overlapping21,
			Review: func(_ context.Context, _ []RestoreFile) error {
				reviewCalls++
				return nil
			},
		})
		var limitErr *RestorePathLimitError
		if !errors.As(err, &limitErr) || limitErr.Count != DefaultGitRestoreMaxPaths+1 || reviewCalls != 0 {
			t.Fatalf("expected 21-target rejection with zero reviews, received err=%v reviews=%d", err, reviewCalls)
		}
	})

	t.Run("staged and worktree counts distinct targets rather than doubled review entries", func(t *testing.T) {
		t.Parallel()
		dir20, paths20, _ := seedRestoreLimitRepo(t, DefaultGitRestoreMaxPaths, "", true)
		var reviewed int
		err := NewManager().Restore(t.Context(), dir20, GitRestoreOpts{
			Paths:    paths20,
			Staged:   true,
			Worktree: true,
			Review: func(_ context.Context, files []RestoreFile) error {
				reviewed += len(files)
				return nil
			},
		})
		testutil.FailErr(t, "restore 20 staged and worktree targets", err)
		if reviewed != DefaultGitRestoreMaxPaths*2 {
			t.Fatalf("expected %d staged+worktree review entries, received %d", DefaultGitRestoreMaxPaths*2, reviewed)
		}
		if staged := strings.TrimSpace(gittest.Run(t, dir20, "diff", "--cached", "--name-only")); staged != "" {
			t.Fatalf("staged index entries remained after 20-target restore: %s", staged)
		}

		dir21, paths21, headSHA := seedRestoreLimitRepo(t, DefaultGitRestoreMaxPaths+1, "", true)
		var reviewCalls int
		err = NewManager().Restore(t.Context(), dir21, GitRestoreOpts{
			Paths:    paths21,
			Staged:   true,
			Worktree: true,
			Review: func(_ context.Context, _ []RestoreFile) error {
				reviewCalls++
				return nil
			},
		})
		var limitErr *RestorePathLimitError
		if !errors.As(err, &limitErr) {
			t.Fatalf("expected RestorePathLimitError for 21 staged+worktree targets, received %v", err)
		}
		if limitErr.Count != DefaultGitRestoreMaxPaths+1 || limitErr.Max != DefaultGitRestoreMaxPaths {
			t.Fatalf("unexpected staged+worktree limit counts: count=%d max=%d", limitErr.Count, limitErr.Max)
		}
		if reviewCalls != 0 {
			t.Fatalf("review ran %d times on rejected staged+worktree restore", reviewCalls)
		}
		stagedNames := strings.Fields(strings.TrimSpace(gittest.Run(t, dir21, "diff", "--cached", "--name-only")))
		if len(stagedNames) != DefaultGitRestoreMaxPaths+1 {
			t.Fatalf("index changed on rejected restore: %d staged files remain", len(stagedNames))
		}
		if gotHead := strings.TrimSpace(gittest.Run(t, dir21, "rev-parse", "HEAD")); gotHead != headSHA {
			t.Fatalf("HEAD changed on rejected staged+worktree restore: %s != %s", gotHead, headSHA)
		}
	})

	t.Run("literal pathspecs are preserved when counting targets", func(t *testing.T) {
		t.Parallel()
		dir, _, _ := seedRestoreLimitRepo(t, DefaultGitRestoreMaxPaths+1, "", false)
		literal := "f*.txt"
		testutil.FailErr(t, "seed literal glob filename", os.WriteFile(filepath.Join(dir, literal), []byte("literal-base\n"), 0o644))
		gittest.Run(t, dir, "add", "--", literal)
		gittest.Run(t, dir, "commit", "-m", "Add literal wildcard file")
		testutil.FailErr(t, "modify literal glob filename", os.WriteFile(filepath.Join(dir, literal), []byte("literal-dirty\n"), 0o644))

		var reviewed []string
		err := NewManager().Restore(t.Context(), dir, GitRestoreOpts{
			Paths: []string{literal},
			Review: func(_ context.Context, files []RestoreFile) error {
				for _, f := range files {
					reviewed = append(reviewed, f.Path)
				}
				return nil
			},
		})
		testutil.FailErr(t, "restore literal wildcard filename", err)
		if len(reviewed) != 1 || reviewed[0] != literal {
			t.Fatalf("literal pathspec expanded unexpectedly: %v", reviewed)
		}
	})
}
