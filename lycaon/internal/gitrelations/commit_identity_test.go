package gitrelations_test

import (
	"path/filepath"
	"reflect"
	"strings"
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

func TestEditedMovesAndLineCountsIgnoreDisplaySettings(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		return runGitFixture(t, dir, args...)
	}
	git("init")
	moves := map[string]string{"alpha": "one", "beta": "two"}
	for src := range moves {
		writeFixtureFile(t, filepath.Join(dir, src), []byte(strings.Repeat(src+"\n", 16)+"before\n"))
	}
	// A unique line crosses a repeated block. Different diff algorithms can
	// keep either side of that crossing as unchanged context.
	block := strings.Repeat("common\n", 10)
	writeFixtureFile(t, filepath.Join(dir, "order"), []byte(block+"unique\n"))
	git("add", ".")
	git("commit", "-m", "original")
	for src, dst := range moves {
		git("mv", src, dst)
		writeFixtureFile(t, filepath.Join(dir, dst), []byte(strings.Repeat(src+"\n", 16)+"after\n"))
	}
	writeFixtureFile(t, filepath.Join(dir, "order"), []byte("unique\n"+block))
	git("add", ".")
	r := gitrelations.NewReader(gitrelations.Config{RootID: "repo", RootDir: dir})
	status := func() []recordrelations.GitStatusRow {
		t.Helper()
		rows, gaps, err := r.Status(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "staged changes", err)
		if len(gaps) > 0 {
			t.Fatalf("status gaps: %+v", gaps)
		}
		return rows
	}
	staged := status()
	if len(staged) != 3 || staged[0].IndexStatus != "R" || staged[2].IndexStatus != "R" {
		t.Fatalf("want two staged renames and an edit, got %+v", staged)
	}
	git("config", "status.renameLimit", "1")
	if got := status(); !reflect.DeepEqual(got, staged) {
		t.Errorf("limited status = %+v, want %+v", got, staged)
	}
	git("commit", "-m", "move and edit")
	sha := git("rev-parse", "HEAD")
	files := func() []recordrelations.GitCommitFilesRow {
		t.Helper()
		rows, gaps, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": sha}})
		testutil.FailErr(t, "committed changes", err)
		if len(gaps) > 0 {
			t.Fatalf("commit gaps: %+v", gaps)
		}
		return rows
	}
	want := files()
	if len(want) != 3 {
		t.Fatalf("want two committed renames and an edit, got %+v", want)
	}
	for _, row := range want {
		if row.Path != "order" && (row.Status != "R" || row.OldPath == nil || moves[*row.OldPath] != row.Path) {
			t.Fatalf("lost edited move: %+v", row)
		}
		if row.Added == nil || *row.Added != 1 || row.Deleted == nil || *row.Deleted != 1 {
			t.Fatalf("want one added and one deleted line in %s", row.Path)
		}
	}
	git("config", "diff.algorithm", "patience")
	if got := files(); !reflect.DeepEqual(got, want) {
		t.Errorf("diff algorithm changed the committed line counts: %+v", got)
	}
	git("config", "diff.renameLimit", "1")
	if got := files(); !reflect.DeepEqual(got, want) {
		t.Errorf("limited commit files = %+v, want %+v", got, want)
	}
}
