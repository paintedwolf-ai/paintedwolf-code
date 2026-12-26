package gitrelations_test

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCommitFilesUseCommitIdentityAndFirstParent(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		return runGitFixture(t, dir, args...)
	}
	git("init", "-b", "main")
	writeFixtureFile(t, filepath.Join(dir, "start"), []byte("first\n"))
	git("add", "start")
	git("commit", "-m", "début")
	root := git("rev-parse", "HEAD")
	git("checkout", "-b", "side")
	// A gitlink names a commit without requiring a checkout of the submodule.
	git("update-index", "--add", "--cacheinfo", "160000,"+root+",module")
	git("commit", "-m", "add module")
	side := git("rev-parse", "HEAD")
	git("checkout", "main")
	writeFixtureFile(t, filepath.Join(dir, "other"), []byte("other\n"))
	git("add", "other")
	git("commit", "-m", "other")
	main := git("rev-parse", "HEAD")
	git("merge", "--no-ff", "side", "-m", "merge side")
	merge := git("rev-parse", "HEAD")
	git("tag", "-a", "release", "-m", "release", side)
	git("tag", "-a", "snapshot", "-m", "snapshot", "HEAD^{tree}")
	git("branch", "unrelated", git("commit-tree", "HEAD^{tree}", "-m", "another root"))

	git("init", "module")
	runGitFixture(t, filepath.Join(dir, "module"), "commit", "--allow-empty", "-m", "new module head")
	git("mv", "start", "renamed")
	paths := map[string]string{root: "start", side: "module", main: "other", merge: "module"}
	for _, mode := range []string{"default", "off", "combined"} {
		t.Run(mode, func(t *testing.T) {
			if mode != "default" {
				runGitFixture(t, dir, "config", "log.showRoot", "false")
				runGitFixture(t, dir, "config", "diff.renames", "false")
				if mode == "combined" {
					runGitFixture(t, dir, "config", "status.renames", "false")
				}
				runGitFixture(t, dir, "config", "log.diffMerges", mode)
				runGitFixture(t, dir, "config", "diff.ignoreSubmodules", "all")
				runGitFixture(t, dir, "config", "i18n.logOutputEncoding", "ISO-8859-1")
			}
			r := gitrelations.NewReader(gitrelations.Config{RootID: "repo", RootDir: dir})
			checkCommitFiles(t, r, paths, root)
			rows, gaps, err := r.Status(t.Context(), recordrelations.Request{})
			testutil.FailErr(t, "status", err)
			want := []recordrelations.GitStatusRow{
				{RootId: "repo", Path: "module", WorktreeStatus: "M"},
				{RootId: "repo", Path: "renamed", IndexStatus: "R"},
			}
			if len(gaps) > 0 || !reflect.DeepEqual(rows, want) {
				t.Errorf("status = %+v with gaps %+v, want %+v", rows, gaps, want)
			}
		})
	}
}

func checkCommitFiles(t *testing.T, r *gitrelations.Reader, paths map[string]string, root string) {
	t.Helper()
	ctx := recordrelations.WithStatementScope(t.Context())
	commits, gaps, err := r.Commits(ctx, recordrelations.Request{})
	testutil.FailErr(t, "history", err)
	if len(gaps) != 0 || len(commits) != len(paths) {
		t.Fatalf("history = %+v, gaps = %+v", commits, gaps)
	}
	byCommit := make(map[string][]recordrelations.GitCommitsRow)
	ids := make(map[string]bool)
	for _, c := range commits {
		ids[c.Sha] = true
		byCommit[c.Sha] = append(byCommit[c.Sha], c)
		if paths[c.Sha] == "" || c.Sha == root && c.Subject != "début" {
			t.Errorf("unexpected commit %+v", c)
		}
	}
	refs, gaps, err := r.Refs(ctx, recordrelations.Request{})
	testutil.FailErr(t, "refs", err)
	if len(gaps) != 0 || len(refs) != 5 {
		t.Fatalf("refs = %+v, gaps = %+v", refs, gaps)
	}
	for _, ref := range refs {
		ids[ref.Sha] = true
	}

	files := func(filters map[string]any) []recordrelations.GitCommitFilesRow {
		t.Helper()
		rows, gaps, err := r.CommitFiles(ctx, recordrelations.Request{Equal: filters})
		testutil.FailErr(t, "commit files", err)
		if len(gaps) != 0 {
			t.Errorf("commit files for %v had gaps %+v", filters, gaps)
		}
		return rows
	}
	byID := make(map[string][]recordrelations.GitCommitFilesRow)
	for _, row := range files(nil) {
		byID[row.Sha] = append(byID[row.Sha], row)
	}
	for id := range ids {
		want := byID[id]
		if path, ok := paths[id]; ok && (len(want) != 1 || want[0].Path != path || want[0].Status != "A") {
			t.Errorf("history at %s = %+v, want addition of %q", id, want, path)
		}
		key := map[string]any{"sha": id}
		got, gaps, err := r.Commits(ctx, recordrelations.Request{Equal: key})
		testutil.FailErr(t, "commit by ID", err)
		if len(gaps) != 0 || !reflect.DeepEqual(got, byCommit[id]) {
			t.Errorf("commit at %s = %+v with gaps %+v, full history gives %+v", id, got, gaps, byCommit[id])
		}
		if got := files(key); !reflect.DeepEqual(got, want) {
			t.Errorf("files at %s = %+v, full history gives %+v", id, got, want)
		}
	}
	if rows := files(map[string]any{"path": "module"}); len(rows) != 2 {
		t.Errorf("module history = %+v, want the side commit and its merge", rows)
	}
}
