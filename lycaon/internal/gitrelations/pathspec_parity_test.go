package gitrelations_test

import (
	"bytes"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestPathFilterParityAndPushdownControl proves that WHERE path = ? on
// git_commit_files and git_status produces the exact same rows (status,
// old_path, added, deleted, index_status, worktree_status) as the authorized
// full scan filtered afterward — across committed renames, staged renames,
// literal pathspec metacharacters, and cross-visibility renames — and runs the
// prior pathspec pushdown as an observed failing control.
func TestPathFilterParityAndPushdownControl(t *testing.T) {
	repoDir := t.TempDir()
	runGitFixture(t, repoDir, "init")

	writeFixtureFile(t, filepath.Join(repoDir, "old.txt"), []byte("old alpha\nold beta\nold gamma\nold delta\n"))
	writeFixtureFile(t, filepath.Join(repoDir, "hidden_old.txt"), []byte("hidden one\nhidden two\nhidden three\nhidden four\n"))
	writeFixtureFile(t, filepath.Join(repoDir, "s_old.txt"), []byte("staged one\nstaged two\nstaged three\nstaged four\n"))
	writeFixtureFile(t, filepath.Join(repoDir, "glob[1]*:file.txt"), []byte("literal v1\n"))
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "commit", "-m", "initial")

	// Commit 2: committed rename, cross-visibility rename, and literal-metachar edit.
	runGitFixture(t, repoDir, "mv", "old.txt", "new.txt")
	runGitFixture(t, repoDir, "mv", "hidden_old.txt", "visible_new.txt")
	writeFixtureFile(t, filepath.Join(repoDir, "glob[1]*:file.txt"), []byte("literal v1\nliteral v2\n"))
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "commit", "-m", "renames and literal metachar")
	renameSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	// Working tree: staged rename + unstaged edit on literal-metachar path.
	runGitFixture(t, repoDir, "mv", "s_old.txt", "s_new.txt")
	writeFixtureFile(t, filepath.Join(repoDir, "glob[1]*:file.txt"), []byte("literal v1\nliteral v2\ndirty\n"))

	reader := gitrelations.NewReader(gitrelations.Config{
		RootID:  "root-parity",
		RootDir: repoDir,
		PathVisible: func(rel string) bool {
			return rel != "hidden_old.txt"
		},
	})

	// 1. git_commit_files parity: full scan filtered by path == WHERE path = ? (both with and without sha).
	fullFiles, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "full commit_files", err)

	for _, targetPath := range []string{"new.txt", "visible_new.txt", "glob[1]*:file.txt"} {
		var wantAll, wantAtRename []recordrelations.GitCommitFilesRow
		for _, row := range fullFiles {
			if row.Path == targetPath {
				wantAll = append(wantAll, row)
				if row.Sha == renameSHA {
					wantAtRename = append(wantAtRename, row)
				}
			}
		}
		if len(wantAtRename) != 1 {
			t.Fatalf("full scan for %q at renameSHA = %+v, want 1 row", targetPath, wantAtRename)
		}

		gotPathOnly, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{
			Equal: map[string]any{"path": targetPath},
		})
		testutil.FailErr(t, "commit_files path="+targetPath, err)
		if !reflect.DeepEqual(gotPathOnly, wantAll) {
			t.Fatalf("commit_files WHERE path=%q mismatch:\n got: %+v\nwant: %+v", targetPath, gotPathOnly, wantAll)
		}

		gotSHAPath, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{
			Equal: map[string]any{"sha": renameSHA, "path": targetPath},
		})
		testutil.FailErr(t, "commit_files sha+path="+targetPath, err)
		if !reflect.DeepEqual(gotSHAPath, wantAtRename) {
			t.Fatalf("commit_files WHERE sha+path=%q mismatch:\n got: %+v\nwant: %+v", targetPath, gotSHAPath, wantAtRename)
		}
	}

	// Verify exact rename semantics on committed rename and cross-visibility rename.
	gotNew, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{
		Equal: map[string]any{"sha": renameSHA, "path": "new.txt"},
	})
	testutil.FailErr(t, "rename new.txt", err)
	if len(gotNew) != 1 || gotNew[0].Status != "R" || gotNew[0].OldPath == nil || *gotNew[0].OldPath != "old.txt" || gotNew[0].Added == nil || *gotNew[0].Added != 0 {
		t.Fatalf("committed rename row mismatch: %+v", gotNew)
	}

	gotCrossVis, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{
		Equal: map[string]any{"sha": renameSHA, "path": "visible_new.txt"},
	})
	testutil.FailErr(t, "cross-visibility rename", err)
	if len(gotCrossVis) != 1 || gotCrossVis[0].Status != "R" || gotCrossVis[0].OldPath != nil || gotCrossVis[0].Added == nil || *gotCrossVis[0].Added != 0 {
		t.Fatalf("cross-visibility rename row mismatch (must stay R with nil hidden old_path and 0 added): %+v", gotCrossVis)
	}

	// 2. git_status parity: full scan filtered by path == WHERE path = ? for staged rename and literal-metachar path.
	fullStatus, _, err := reader.Status(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "full status", err)
	for _, targetPath := range []string{"s_new.txt", "glob[1]*:file.txt"} {
		var want []recordrelations.GitStatusRow
		for _, row := range fullStatus {
			if row.Path == targetPath {
				want = append(want, row)
			}
		}
		if len(want) != 1 {
			t.Fatalf("full status for %q = %+v, want 1 row", targetPath, want)
		}
		got, _, err := reader.Status(t.Context(), recordrelations.Request{
			Equal: map[string]any{"path": targetPath},
		})
		testutil.FailErr(t, "status path="+targetPath, err)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("status WHERE path=%q mismatch:\n got: %+v\nwant: %+v", targetPath, got, want)
		}
	}
	gotStagedRename, _, err := reader.Status(t.Context(), recordrelations.Request{
		Equal: map[string]any{"path": "s_new.txt"},
	})
	testutil.FailErr(t, "staged rename status", err)
	if len(gotStagedRename) != 1 || gotStagedRename[0].IndexStatus != "R" {
		t.Fatalf("staged rename status = %+v, want IndexStatus=R", gotStagedRename)
	}

	// 3. Observed failing control: pushing destination pathspec before rename detection
	// turns both committed and staged renames into additions ('A').
	var diffCtrl bytes.Buffer
	_, code, err := gitexec.RunTo(t.Context(), repoDir, []string{
		"diff-tree", "--root", "-m", "--first-parent", "--no-commit-id", "-r", "-M", "-C", "-z", "--name-status", renameSHA, "--", "new.txt",
	}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true}, &diffCtrl)
	testutil.FailErr(t, "control diff-tree pushdown", err)
	if code != 0 || !strings.HasPrefix(diffCtrl.String(), "A\x00new.txt\x00") {
		t.Fatalf("control diff-tree pushdown did not misclassify rename as A: code=%d out=%q", code, diffCtrl.String())
	}

	var statusCtrl bytes.Buffer
	_, code, err = gitexec.RunTo(t.Context(), repoDir, []string{
		"status", "--porcelain=v1", "-z", "--untracked-files=all", "--", "s_new.txt",
	}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true}, &statusCtrl)
	testutil.FailErr(t, "control status pushdown", err)
	if code != 0 || !strings.HasPrefix(statusCtrl.String(), "A  s_new.txt\x00") {
		t.Fatalf("control status pushdown did not misclassify staged rename as A: code=%d out=%q", code, statusCtrl.String())
	}
	t.Logf("observed failing control confirmed: diff-tree pushdown=%q, status pushdown=%q", diffCtrl.String(), statusCtrl.String())
}

// sideBranchFixture has a side branch that edited sub/target.txt, and main
// checked out where the branch started.
type sideBranchFixture struct {
	repoDir string
	sideSHA string
}

func newSideBranchFixture(t *testing.T, sideBody string) sideBranchFixture {
	t.Helper()
	f := sideBranchFixture{repoDir: t.TempDir()}
	runGitFixture(t, f.repoDir, "init")
	writeFixtureFile(t, filepath.Join(f.repoDir, "sub", "target.txt"), []byte("base line\n"))
	writeFixtureFile(t, filepath.Join(f.repoDir, "other.txt"), []byte("other base\n"))
	runGitFixture(t, f.repoDir, "add", ".")
	runGitFixture(t, f.repoDir, "commit", "-m", "base")
	runGitFixture(t, f.repoDir, "checkout", "-b", "side")
	f.sideSHA = f.commit(t, "sub/target.txt", sideBody)
	runGitFixture(t, f.repoDir, "checkout", "main")
	return f
}

func (f sideBranchFixture) commit(t *testing.T, path, body string) string {
	t.Helper()
	writeFixtureFile(t, filepath.Join(f.repoDir, filepath.FromSlash(path)), []byte(body))
	runGitFixture(t, f.repoDir, "add", path)
	runGitFixture(t, f.repoDir, "commit", "-m", "edit "+path)
	return runGitFixture(t, f.repoDir, "rev-parse", "HEAD")
}

func (f sideBranchFixture) targetAt(t *testing.T, revision string) string {
	t.Helper()
	return runGitFixture(t, f.repoDir, "show", revision+":sub/target.txt")
}

// simplifiedHistory lists the target's commits the way Git does by default,
// which leaves out history a merge did not need.
func (f sideBranchFixture) simplifiedHistory(t *testing.T, mergeSHA string) string {
	t.Helper()
	var out bytes.Buffer
	_, code, err := gitexec.RunTo(t.Context(), f.repoDir, []string{
		"rev-list", mergeSHA, "--", ":(literal)sub/target.txt",
	}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true}, &out)
	testutil.FailErr(t, "simplified rev-list", err)
	if code != 0 {
		t.Fatalf("simplified rev-list exited %d: %q", code, out.String())
	}
	return out.String()
}

// requireParity checks, from the repository root and from sub/, that the
// target's rows are the same whether the full scan is filtered afterwards or the
// query names the path, with or without a commit. mergeRows is how many rows the
// merge itself has against its first parent.
func (f sideBranchFixture) requireParity(t *testing.T, mergeSHA string, mergeRows int, pinnedSHAs ...string) {
	t.Helper()
	for _, root := range []struct{ name, dir, path string }{
		{"repository root", f.repoDir, "sub/target.txt"},
		{"subdirectory root", filepath.Join(f.repoDir, "sub"), "target.txt"},
	} {
		t.Run(root.name, func(t *testing.T) {
			reader := gitrelations.NewReader(gitrelations.Config{RootID: "root-parity", RootDir: root.dir})
			fullRows, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "full scan", err)
			var want []recordrelations.GitCommitFilesRow
			bySHA := map[string][]recordrelations.GitCommitFilesRow{}
			for _, row := range fullRows {
				if row.Path == root.path {
					want = append(want, row)
					bySHA[row.Sha] = append(bySHA[row.Sha], row)
				}
			}
			if len(bySHA[f.sideSHA]) != 1 {
				t.Fatalf("expected side commit %s in full scan for %q, got %+v", f.sideSHA, root.path, want)
			}
			if len(bySHA[mergeSHA]) != mergeRows {
				t.Fatalf("expected %d rows on merge %s vs its first parent, got %+v", mergeRows, mergeSHA, bySHA[mergeSHA])
			}

			byPath := recordrelations.Request{Equal: map[string]any{"path": root.path}}
			gotPathOnly, _, err := reader.CommitFiles(t.Context(), byPath)
			testutil.FailErr(t, "path only", err)
			if !reflect.DeepEqual(gotPathOnly, want) {
				t.Fatalf("path-only vs full scan mismatch:\n got: %+v\nwant: %+v", gotPathOnly, want)
			}
			for _, sha := range append([]string{f.sideSHA, mergeSHA}, pinnedSHAs...) {
				gotPinned, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{
					Equal: map[string]any{"sha": sha, "path": root.path},
				})
				testutil.FailErr(t, "pinned "+sha, err)
				if len(gotPinned) != len(bySHA[sha]) || (len(gotPinned) > 0 && !reflect.DeepEqual(gotPinned, bySHA[sha])) {
					t.Fatalf("pinned %s mismatch:\n got: %+v\nwant: %+v", sha, gotPinned, bySHA[sha])
				}
			}

			tight := gitrelations.NewReader(gitrelations.Config{RootID: "root-tight", RootDir: root.dir, MaxCommitFilesWork: 1})
			_, _, err = tight.CommitFiles(t.Context(), byPath)
			if !errors.Is(err, gitrelations.ErrWorkBudget) || !errors.Is(err, graph.ErrLimit) {
				t.Fatalf("tight budget err = %v, want ErrWorkBudget/graph.ErrLimit", err)
			}
		})
	}
}

func TestPathQueryKeepsASideCommitItsMergeDiscarded(t *testing.T) {
	f := newSideBranchFixture(t, "base line\nside edit\n")
	f.commit(t, "other.txt", "other main\n")
	runGitFixture(t, f.repoDir, "merge", "-s", "ours", "--no-ff", "side", "-m", "merge keeping P1")
	mergeSHA := runGitFixture(t, f.repoDir, "rev-parse", "HEAD")
	merged := f.targetAt(t, mergeSHA)
	if merged != f.targetAt(t, mergeSHA+"^1") || merged == f.targetAt(t, mergeSHA+"^2") {
		t.Fatal("fixture invariant failed: the merge must keep P1 and differ from P2")
	}

	f.requireParity(t, mergeSHA, 0)
	if history := f.simplifiedHistory(t, mergeSHA); strings.Contains(history, f.sideSHA) {
		t.Fatalf("control simplified rev-list did not omit side commit %s: %q", f.sideSHA, history)
	}
}

func TestPathQueryKeepsAMergeThatAdoptedItsSideBranch(t *testing.T) {
	f := newSideBranchFixture(t, "base line\nside adopted\n")
	f.commit(t, "other.txt", "other main\n")
	runGitFixture(t, f.repoDir, "merge", "--no-ff", "side", "-m", "merge adopting P2")
	mergeSHA := runGitFixture(t, f.repoDir, "rev-parse", "HEAD")
	merged := f.targetAt(t, mergeSHA)
	if merged == f.targetAt(t, mergeSHA+"^1") || merged != f.targetAt(t, mergeSHA+"^2") {
		t.Fatal("fixture invariant failed: the merge must differ from P1 and match P2")
	}

	f.requireParity(t, mergeSHA, 1)
	if history := f.simplifiedHistory(t, mergeSHA); strings.Contains(history, mergeSHA) {
		t.Fatalf("control simplified rev-list did not omit merge %s: %q", mergeSHA, history)
	}
}

func TestPathQueryAgreesOnAMergeUnlikeEitherParent(t *testing.T) {
	f := newSideBranchFixture(t, "side version\n")
	mainSHA := f.commit(t, "sub/target.txt", "main version\n")
	// The merge is held open so its resolution can differ from both parents.
	runGitFixture(t, f.repoDir, "merge", "-s", "ours", "--no-commit", "--no-ff", "side")
	mergeSHA := f.commit(t, "sub/target.txt", "combined distinct resolution\n")
	merged := f.targetAt(t, mergeSHA)
	if merged == f.targetAt(t, mergeSHA+"^1") || merged == f.targetAt(t, mergeSHA+"^2") {
		t.Fatal("fixture invariant failed: the merge must differ from both parents")
	}

	f.requireParity(t, mergeSHA, 1, mainSHA)
}
