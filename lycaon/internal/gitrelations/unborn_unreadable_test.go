package gitrelations_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReadViewDistinguishesUnbornBranchFromMissingObjectAndDamagedRef(t *testing.T) {
	// 1. Fresh repository with unborn branch: empty rows, zero gaps.
	t.Run("unborn_new_repo", func(t *testing.T) {
		dir := t.TempDir()
		runGitFixture(t, dir, "init", "-b", "main")
		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-unborn", RootDir: dir})

		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "unborn commits", err)
		if len(commits) != 0 || len(gaps) != 0 {
			t.Fatalf("unborn commits = (%+v, gaps=%+v), want empty with no gaps", commits, gaps)
		}
		files, gaps, err := r.CommitFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "unborn commit_files", err)
		if len(files) != 0 || len(gaps) != 0 {
			t.Fatalf("unborn commit_files = (%+v, gaps=%+v), want empty with no gaps", files, gaps)
		}
	})

	// 2. Missing HEAD commit object: unreadable gap on both tables, never empty-complete.
	t.Run("missing_commit_object", func(t *testing.T) {
		dir := t.TempDir()
		runGitFixture(t, dir, "init", "-b", "main")
		runGitFixture(t, dir, "config", "user.email", "test@example.com")
		runGitFixture(t, dir, "config", "user.name", "Test")
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o600))
		runGitFixture(t, dir, "add", "a.txt")
		runGitFixture(t, dir, "commit", "-m", "initial")
		sha := strings.TrimSpace(runGitFixture(t, dir, "rev-parse", "HEAD"))
		objPath := filepath.Join(dir, ".git", "objects", sha[:2], sha[2:])
		testutil.FailErr(t, "remove head commit object", os.Remove(objPath))

		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-missing-obj", RootDir: dir})
		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "missing object commits", err)
		if len(commits) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("missing object commits = (%+v, gaps=%+v), want empty with ledger_unavailable gap", commits, gaps)
		}
		files, gaps, err := r.CommitFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "missing object commit_files", err)
		if len(files) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("missing object commit_files = (%+v, gaps=%+v), want empty with ledger_unavailable gap", files, gaps)
		}
	})

	// 3. Damaged branch ref file: unreadable gap on both tables, never empty-complete.
	t.Run("damaged_branch_file", func(t *testing.T) {
		dir := t.TempDir()
		runGitFixture(t, dir, "init", "-b", "main")
		runGitFixture(t, dir, "config", "user.email", "test@example.com")
		runGitFixture(t, dir, "config", "user.name", "Test")
		testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("hello\n"), 0o600))
		runGitFixture(t, dir, "add", "a.txt")
		runGitFixture(t, dir, "commit", "-m", "initial")
		refPath := filepath.Join(dir, ".git", "refs", "heads", "main")
		testutil.FailErr(t, "corrupt branch ref", os.WriteFile(refPath, []byte("not-a-valid-sha\n"), 0o600))

		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-damaged-ref", RootDir: dir})
		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "damaged ref commits", err)
		if len(commits) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("damaged ref commits = (%+v, gaps=%+v), want empty with ledger_unavailable gap", commits, gaps)
		}
		files, gaps, err := r.CommitFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "damaged ref commit_files", err)
		if len(files) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("damaged ref commit_files = (%+v, gaps=%+v), want empty with ledger_unavailable gap", files, gaps)
		}
	})
}

func TestReadViewTreatsOnlySymbolicRefExitOneAsDetached(t *testing.T) {
	dir := t.TempDir()
	runGitFixture(t, dir, "init", "-b", "main")
	tipSHA := strings.Repeat("a", 40)

	for _, tc := range []struct {
		name     string
		symCode  int
		symOut   string
		detached bool
	}{
		{name: "exit_1_is_detached", symCode: 1, detached: true},
		{name: "exit_128_is_unreadable", symCode: 128},
		{name: "exit_2_is_unreadable", symCode: 2},
		{name: "exit_0_empty_is_unreadable", symCode: 0, symOut: "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gitrelations.NewReader(gitrelations.Config{
				RootID:  "r-sym",
				RootDir: dir,
				RunGit: func(_ context.Context, _ string, args []string, dst io.Writer) (int, error) {
					switch args[0] {
					case "rev-parse":
						if args[len(args)-1] == "HEAD^{commit}" {
							_, _ = io.WriteString(dst, tipSHA+"\n")
							return 0, nil
						}
						return 1, nil
					case "symbolic-ref":
						if tc.symOut != "" {
							_, _ = io.WriteString(dst, tc.symOut)
						}
						return tc.symCode, nil
					case "for-each-ref":
						return 0, nil
					default:
						return 0, nil
					}
				},
			})

			refs, gaps, err := r.Refs(t.Context(), recordrelations.Request{
				Equal: map[string]any{"name": "HEAD"},
			})
			testutil.FailErr(t, tc.name+" refs", err)
			if tc.detached {
				if len(gaps) != 0 || len(refs) != 1 || refs[0].Name != "HEAD" || refs[0].Sha != tipSHA || refs[0].IsHead != 1 {
					t.Fatalf("%s refs = (%+v, gaps=%+v), want synthetic HEAD row with no gaps", tc.name, refs, gaps)
				}
				return
			}
			if len(refs) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
				t.Fatalf("%s refs = (%+v, gaps=%+v), want empty with ledger_unavailable gap", tc.name, refs, gaps)
			}

			commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, tc.name+" commits", err)
			if len(commits) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
				t.Fatalf("%s commits = (%+v, gaps=%+v), want empty with ledger_unavailable gap", tc.name, commits, gaps)
			}
		})
	}

	t.Run("rev_parse_head_commit_exit_128_is_unreadable_without_unborn_probe", func(t *testing.T) {
		symCalled := false
		r := gitrelations.NewReader(gitrelations.Config{
			RootID:  "r-rp128",
			RootDir: dir,
			RunGit: func(_ context.Context, _ string, args []string, _ io.Writer) (int, error) {
				if args[0] == "rev-parse" && args[len(args)-1] == "HEAD^{commit}" {
					return 128, nil
				}
				if args[0] == "symbolic-ref" {
					symCalled = true
				}
				return 0, nil
			},
		})
		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "rev-parse 128 commits", err)
		if len(commits) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("rev-parse 128 commits = (%+v, gaps=%+v), want empty with ledger_unavailable gap", commits, gaps)
		}
		if symCalled {
			t.Fatal("symbolic-ref should not be called when rev-parse HEAD^{commit} exits 128")
		}
	})
}
