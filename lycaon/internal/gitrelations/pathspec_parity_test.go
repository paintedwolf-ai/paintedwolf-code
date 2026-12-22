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

// TestCommitFilesMergeDiscardingSideBranchParityAndControl proves that across
// all three merge resolutions — (1) retaining P1 (discarding side edit),
// (2) adopting P2 unchanged (differs from P1), and (3) a distinct resolution
// differing from both P1 and P2 — path-limited, pinned-SHA, and unfiltered
// git_commit_files queries all agree (including for a subdirectory root),
// bounded work still yields a typed budget stop, and omitting --full-history
// or --show-pulls reproduces the respective omissions as observed failing controls.
func TestCommitFilesMergeDiscardingSideBranchParityAndControl(t *testing.T) {
	checkParity := func(t *testing.T, label, rootDir, queryPath string, pinnedSHAs []string, wantMergeHasRow bool, sideSHA, mergeSHA string) {
		t.Helper()
		reader := gitrelations.NewReader(gitrelations.Config{
			RootID:  "root-" + label,
			RootDir: rootDir,
		})

		fullRows, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, label+" full", err)
		var wantForPath, wantAtSide, wantAtMerge []recordrelations.GitCommitFilesRow
		bySHA := map[string][]recordrelations.GitCommitFilesRow{}
		for _, row := range fullRows {
			if row.Path != queryPath {
				continue
			}
			wantForPath = append(wantForPath, row)
			bySHA[row.Sha] = append(bySHA[row.Sha], row)
			if row.Sha == sideSHA {
				wantAtSide = append(wantAtSide, row)
			}
			if row.Sha == mergeSHA {
				wantAtMerge = append(wantAtMerge, row)
			}
		}
		if len(wantAtSide) != 1 {
			t.Fatalf("%s: expected side commit %s in full scan for %q, got %+v", label, sideSHA, queryPath, wantForPath)
		}
		if wantMergeHasRow && len(wantAtMerge) != 1 {
			t.Fatalf("%s: expected 1 row on merge %s vs P1, got %+v", label, mergeSHA, wantAtMerge)
		}
		if !wantMergeHasRow && len(wantAtMerge) != 0 {
			t.Fatalf("%s: expected 0 rows on discarding merge %s vs P1, got %+v", label, mergeSHA, wantAtMerge)
		}

		gotPathOnly, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{
			Equal: map[string]any{"path": queryPath},
		})
		testutil.FailErr(t, label+" path-only", err)
		if !reflect.DeepEqual(gotPathOnly, wantForPath) {
			t.Fatalf("%s: path-only vs full scan mismatch:\n got: %+v\nwant: %+v", label, gotPathOnly, wantForPath)
		}

		for _, sha := range pinnedSHAs {
			gotPinned, _, err := reader.CommitFiles(t.Context(), recordrelations.Request{
				Equal: map[string]any{"sha": sha, "path": queryPath},
			})
			testutil.FailErr(t, label+" pinned "+sha, err)
			if len(gotPinned) != len(bySHA[sha]) || (len(gotPinned) > 0 && !reflect.DeepEqual(gotPinned, bySHA[sha])) {
				t.Fatalf("%s: pinned %s mismatch:\n got: %+v\nwant: %+v", label, sha, gotPinned, bySHA[sha])
			}
		}

		// Bounded work check under --full-history --show-pulls must still stop with typed budget error.
		tight := gitrelations.NewReader(gitrelations.Config{
			RootID:             "root-" + label + "-tight",
			RootDir:            rootDir,
			MaxCommitFilesWork: 1,
		})
		_, _, err = tight.CommitFiles(t.Context(), recordrelations.Request{
			Equal: map[string]any{"path": queryPath},
		})
		if !errors.Is(err, gitrelations.ErrWorkBudget) || !errors.Is(err, graph.ErrLimit) {
			t.Fatalf("%s: tight --full-history --show-pulls budget err = %v, want ErrWorkBudget/graph.ErrLimit", label, err)
		}
	}

	t.Run("take_p1_discarding_merge", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		subDir := filepath.Join(repoDir, "sub")
		writeFixtureFile(t, filepath.Join(subDir, "target.txt"), []byte("base line\n"))
		writeFixtureFile(t, filepath.Join(repoDir, "other.txt"), []byte("other base\n"))
		runGitFixture(t, repoDir, "add", ".")
		runGitFixture(t, repoDir, "commit", "-m", "base")

		runGitFixture(t, repoDir, "checkout", "-b", "side")
		writeFixtureFile(t, filepath.Join(subDir, "target.txt"), []byte("base line\nside edit\n"))
		runGitFixture(t, repoDir, "add", "sub/target.txt")
		runGitFixture(t, repoDir, "commit", "-m", "side edit")
		sideSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		runGitFixture(t, repoDir, "checkout", "main")
		writeFixtureFile(t, filepath.Join(repoDir, "other.txt"), []byte("other main\n"))
		runGitFixture(t, repoDir, "add", "other.txt")
		runGitFixture(t, repoDir, "commit", "-m", "main edit")
		runGitFixture(t, repoDir, "merge", "-s", "ours", "--no-ff", "side", "-m", "merge keeping P1")
		mergeSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		// Confirm independent parent trees: merge == P1, merge != P2.
		if runGitFixture(t, repoDir, "show", mergeSHA+":sub/target.txt") != runGitFixture(t, repoDir, "show", mergeSHA+"^1:sub/target.txt") {
			t.Fatal("fixture invariant failed: merge tree != P1")
		}
		if runGitFixture(t, repoDir, "show", mergeSHA+":sub/target.txt") == runGitFixture(t, repoDir, "show", mergeSHA+"^2:sub/target.txt") {
			t.Fatal("fixture invariant failed: merge tree == P2")
		}

		checkParity(t, "p1-repo-root", repoDir, "sub/target.txt", []string{sideSHA, mergeSHA}, false, sideSHA, mergeSHA)
		checkParity(t, "p1-subdir-root", subDir, "target.txt", []string{sideSHA, mergeSHA}, false, sideSHA, mergeSHA)

		// Observed failing control: without --full-history, rev-list omits sideSHA.
		var simplifiedCtrl bytes.Buffer
		_, code, err := gitexec.RunTo(t.Context(), repoDir, []string{
			"rev-list", mergeSHA, "--", ":(literal)sub/target.txt",
		}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true}, &simplifiedCtrl)
		testutil.FailErr(t, "control simplified rev-list", err)
		if code != 0 || strings.Contains(simplifiedCtrl.String(), sideSHA) {
			t.Fatalf("control simplified rev-list did not omit sideSHA %s: code=%d out=%q", sideSHA, code, simplifiedCtrl.String())
		}
		t.Logf("observed failing control confirmed: simplified rev-list omitted sideSHA %s", sideSHA)
	})

	t.Run("take_p2_adopting_side_unchanged", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		subDir := filepath.Join(repoDir, "sub")
		writeFixtureFile(t, filepath.Join(subDir, "target.txt"), []byte("base line\n"))
		writeFixtureFile(t, filepath.Join(repoDir, "other.txt"), []byte("other base\n"))
		runGitFixture(t, repoDir, "add", ".")
		runGitFixture(t, repoDir, "commit", "-m", "base")

		runGitFixture(t, repoDir, "checkout", "-b", "side")
		writeFixtureFile(t, filepath.Join(subDir, "target.txt"), []byte("base line\nside adopted\n"))
		runGitFixture(t, repoDir, "add", "sub/target.txt")
		runGitFixture(t, repoDir, "commit", "-m", "side edit adopted")
		sideSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		runGitFixture(t, repoDir, "checkout", "main")
		writeFixtureFile(t, filepath.Join(repoDir, "other.txt"), []byte("other main\n"))
		runGitFixture(t, repoDir, "add", "other.txt")
		runGitFixture(t, repoDir, "commit", "-m", "main edit")
		runGitFixture(t, repoDir, "merge", "--no-ff", "side", "-m", "merge adopting P2")
		mergeSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		// Confirm independent parent trees: merge != P1, merge == P2.
		if runGitFixture(t, repoDir, "show", mergeSHA+":sub/target.txt") == runGitFixture(t, repoDir, "show", mergeSHA+"^1:sub/target.txt") {
			t.Fatal("fixture invariant failed: merge tree == P1")
		}
		if runGitFixture(t, repoDir, "show", mergeSHA+":sub/target.txt") != runGitFixture(t, repoDir, "show", mergeSHA+"^2:sub/target.txt") {
			t.Fatal("fixture invariant failed: merge tree != P2")
		}

		checkParity(t, "p2-repo-root", repoDir, "sub/target.txt", []string{sideSHA, mergeSHA}, true, sideSHA, mergeSHA)
		checkParity(t, "p2-subdir-root", subDir, "target.txt", []string{sideSHA, mergeSHA}, true, sideSHA, mergeSHA)

		// Observed failing control: --full-history WITHOUT --show-pulls omits mergeSHA
		// because mergeSHA is TREESAME to P2, even though it differs from P1!
		var noShowPullsCtrl bytes.Buffer
		_, code, err := gitexec.RunTo(t.Context(), repoDir, []string{
			"rev-list", "--full-history", mergeSHA, "--", ":(literal)sub/target.txt",
		}, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true}, &noShowPullsCtrl)
		testutil.FailErr(t, "control full-history without show-pulls", err)
		if code != 0 || strings.Contains(noShowPullsCtrl.String(), mergeSHA) {
			t.Fatalf("control rev-list --full-history (no --show-pulls) did not omit mergeSHA %s: code=%d out=%q", mergeSHA, code, noShowPullsCtrl.String())
		}
		t.Logf("observed failing control confirmed: rev-list --full-history without --show-pulls omitted mergeSHA %s (got %q)", mergeSHA, strings.TrimSpace(noShowPullsCtrl.String()))
	})

	t.Run("distinct_merge_resolution", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		subDir := filepath.Join(repoDir, "sub")
		writeFixtureFile(t, filepath.Join(subDir, "target.txt"), []byte("base line\n"))
		runGitFixture(t, repoDir, "add", ".")
		runGitFixture(t, repoDir, "commit", "-m", "base")

		runGitFixture(t, repoDir, "checkout", "-b", "side")
		writeFixtureFile(t, filepath.Join(subDir, "target.txt"), []byte("side version\n"))
		runGitFixture(t, repoDir, "add", "sub/target.txt")
		runGitFixture(t, repoDir, "commit", "-m", "side edit")
		sideSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		runGitFixture(t, repoDir, "checkout", "main")
		writeFixtureFile(t, filepath.Join(subDir, "target.txt"), []byte("main version\n"))
		runGitFixture(t, repoDir, "add", "sub/target.txt")
		runGitFixture(t, repoDir, "commit", "-m", "main edit")
		mainSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		// Merge without committing, then write a distinct resolution differing from both P1 and P2.
		_, _, _ = gitexec.Run(t.Context(), repoDir, []string{"merge", "--no-commit", "--no-ff", "side"}, gitexec.Opts{Profile: gitexec.ProfileHermetic})
		writeFixtureFile(t, filepath.Join(subDir, "target.txt"), []byte("combined distinct resolution\n"))
		runGitFixture(t, repoDir, "add", "sub/target.txt")
		runGitFixture(t, repoDir, "commit", "-m", "merge distinct resolution")
		mergeSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

		// Confirm independent parent trees: merge != P1 and merge != P2.
		mergeBody := runGitFixture(t, repoDir, "show", mergeSHA+":sub/target.txt")
		if mergeBody == runGitFixture(t, repoDir, "show", mergeSHA+"^1:sub/target.txt") || mergeBody == runGitFixture(t, repoDir, "show", mergeSHA+"^2:sub/target.txt") {
			t.Fatal("fixture invariant failed: distinct merge must differ from both P1 and P2")
		}

		checkParity(t, "distinct-repo-root", repoDir, "sub/target.txt", []string{mainSHA, sideSHA, mergeSHA}, true, sideSHA, mergeSHA)
		checkParity(t, "distinct-subdir-root", subDir, "target.txt", []string{mainSHA, sideSHA, mergeSHA}, true, sideSHA, mergeSHA)
	})
}
