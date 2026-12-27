package gitrelations_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReachabilityLookupDistinguishesUnknownCommitFromMissingTipObject(t *testing.T) {
	setupRepo := func(t *testing.T) (dir, firstSHA, tipSHA string) {
		t.Helper()
		dir = t.TempDir()
		runGitFixture(t, dir, "init", "-b", "main")
		runGitFixture(t, dir, "config", "user.email", "test@example.com")
		runGitFixture(t, dir, "config", "user.name", "Test")
		testutil.FailErr(t, "write first", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("one\n"), 0o600))
		runGitFixture(t, dir, "add", "a.txt")
		runGitFixture(t, dir, "commit", "-m", "first")
		firstSHA = strings.TrimSpace(runGitFixture(t, dir, "rev-parse", "HEAD"))

		testutil.FailErr(t, "write second", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("two\n"), 0o600))
		runGitFixture(t, dir, "add", "b.txt")
		runGitFixture(t, dir, "commit", "-m", "second")
		tipSHA = strings.TrimSpace(runGitFixture(t, dir, "rev-parse", "HEAD"))
		return dir, firstSHA, tipSHA
	}

	t.Run("unknown_commit_answers_empty_without_gap", func(t *testing.T) {
		dir, _, _ := setupRepo(t)
		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-unknown", RootDir: dir})
		unknown := strings.Repeat("0", 40)

		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{
			Equal: map[string]any{"sha": unknown},
		})
		testutil.FailErr(t, "unknown commit", err)
		if len(commits) != 0 || len(gaps) != 0 {
			t.Fatalf("unknown commit = (%+v, gaps=%+v), want empty with no gaps", commits, gaps)
		}

		files, gaps, err := r.CommitFiles(t.Context(), recordrelations.Request{
			Equal: map[string]any{"sha": unknown},
		})
		testutil.FailErr(t, "unknown commit_files", err)
		if len(files) != 0 || len(gaps) != 0 {
			t.Fatalf("unknown commit_files = (%+v, gaps=%+v), want empty with no gaps", files, gaps)
		}
	})

	t.Run("existing_commit_with_missing_tip_object_reports_unreadable_gap", func(t *testing.T) {
		dir, firstSHA, tipSHA := setupRepo(t)
		r := gitrelations.NewReader(gitrelations.Config{RootID: "r-missing-tip", RootDir: dir})

		// Pin the statement view to tipSHA, then remove tipSHA's commit object
		// so merge-base fails with exit 128 while firstSHA still exists.
		ctx := recordrelations.WithStatementScope(t.Context())
		initial, gaps, err := r.Commits(ctx, recordrelations.Request{
			Equal: map[string]any{"sha": tipSHA},
		})
		testutil.FailErr(t, "pin statement view", err)
		if len(initial) != 1 || len(gaps) != 0 {
			t.Fatalf("initial tip lookup = (%+v, gaps=%+v), want 1 row and no gaps", initial, gaps)
		}

		tipObj := filepath.Join(dir, ".git", "objects", tipSHA[:2], tipSHA[2:])
		testutil.FailErr(t, "remove tip commit object", os.Remove(tipObj))

		commits, gaps, err := r.Commits(ctx, recordrelations.Request{
			Equal: map[string]any{"sha": firstSHA},
		})
		testutil.FailErr(t, "commits with missing tip object", err)
		if len(commits) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("commits with missing tip = (%+v, gaps=%+v), want empty with ledger_unavailable gap", commits, gaps)
		}

		files, gaps, err := r.CommitFiles(ctx, recordrelations.Request{
			Equal: map[string]any{"sha": firstSHA},
		})
		testutil.FailErr(t, "commit_files with missing tip object", err)
		if len(files) != 0 || len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
			t.Fatalf("commit_files with missing tip = (%+v, gaps=%+v), want empty with ledger_unavailable gap", files, gaps)
		}
	})
}

func TestReadViewAndReachabilityPropagateCommandErrors(t *testing.T) {
	dir := t.TempDir()
	runGitFixture(t, dir, "init", "-b", "main")
	tipSHA := strings.Repeat("a", 40)
	querySHA := strings.Repeat("b", 40)
	ioErr := errors.New("git io error")

	unbornCases := []struct {
		name      string
		failCmd   string
		failErr   error
		wantFatal bool
	}{
		{name: "symbolic_ref_io", failCmd: "symbolic-ref", failErr: ioErr},
		{name: "symbolic_ref_fatal", failCmd: "symbolic-ref", failErr: gitrelations.ErrWorkBudget, wantFatal: true},
		{name: "show_ref_io", failCmd: "show-ref", failErr: ioErr},
		{name: "show_ref_fatal", failCmd: "show-ref", failErr: gitrelations.ErrWorkBudget, wantFatal: true},
		{name: "rev_parse_head_io", failCmd: "rev-parse-head", failErr: ioErr},
		{name: "rev_parse_head_fatal", failCmd: "rev-parse-head", failErr: gitrelations.ErrWorkBudget, wantFatal: true},
	}

	for _, tc := range unbornCases {
		t.Run(tc.name, func(t *testing.T) {
			r := gitrelations.NewReader(gitrelations.Config{
				RootID:  "r-err",
				RootDir: dir,
				RunGit: func(_ context.Context, _ string, args []string, dst io.Writer) (int, error) {
					switch args[0] {
					case "rev-parse":
						if args[len(args)-1] == "HEAD^{commit}" {
							return 1, nil
						}
						if tc.failCmd == "rev-parse-head" {
							return -1, tc.failErr
						}
						return 1, nil
					case "symbolic-ref":
						if tc.failCmd == "symbolic-ref" {
							return -1, tc.failErr
						}
						_, _ = io.WriteString(dst, "refs/heads/main\n")
						return 0, nil
					case "show-ref":
						if tc.failCmd == "show-ref" {
							return -1, tc.failErr
						}
						return 1, nil
					default:
						return 0, nil
					}
				},
			})
			_, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
			if tc.wantFatal {
				if !errors.Is(err, gitrelations.ErrWorkBudget) {
					t.Fatalf("%s err = %v, want ErrWorkBudget", tc.name, err)
				}
				return
			}
			testutil.FailErr(t, tc.name, err)
			if len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
				t.Fatalf("%s gaps = %+v, want ledger_unavailable", tc.name, gaps)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		failErr   error
		wantFatal bool
	}{
		{name: "reachability_malformed_base"},
		{name: "reachability_check_io", failErr: ioErr},
		{name: "reachability_check_fatal", failErr: gitrelations.ErrWorkBudget, wantFatal: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gitrelations.NewReader(gitrelations.Config{
				RootID:  "r-reach-err",
				RootDir: dir,
				RunGit: func(_ context.Context, _ string, args []string, dst io.Writer) (int, error) {
					switch args[0] {
					case "rev-parse":
						if args[len(args)-1] == "HEAD^{commit}" {
							_, _ = io.WriteString(dst, tipSHA+"\n")
							return 0, nil
						}
						return -1, tc.failErr
					case "symbolic-ref":
						_, _ = io.WriteString(dst, "refs/heads/main\n")
						return 0, nil
					case "merge-base":
						if tc.failErr == nil {
							_, _ = io.WriteString(dst, querySHA[:12]+"\n")
							return 0, nil
						}
						return 128, nil
					default:
						return 0, nil
					}
				},
			})
			_, gaps, err := r.Commits(t.Context(), recordrelations.Request{
				Equal: map[string]any{"sha": querySHA},
			})
			if tc.wantFatal {
				if !errors.Is(err, gitrelations.ErrWorkBudget) {
					t.Fatalf("%s err = %v, want ErrWorkBudget", tc.name, err)
				}
				return
			}
			testutil.FailErr(t, tc.name, err)
			if len(gaps) == 0 || gaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
				t.Fatalf("%s gaps = %+v, want ledger_unavailable", tc.name, gaps)
			}
		})
	}
}
