package gitrelations_test

import (
	"bytes"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
