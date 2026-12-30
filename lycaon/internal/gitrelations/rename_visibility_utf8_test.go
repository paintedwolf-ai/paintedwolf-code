package gitrelations_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func hashFixtureBlob(t *testing.T, repoDir string, content string) string {
	t.Helper()
	tmp := filepath.Join(t.TempDir(), "blob.txt")
	writeFixtureFile(t, tmp, []byte(content))
	return runGitFixture(t, repoDir, "hash-object", "-w", tmp)
}

func commitIndexTree(t *testing.T, repoDir, parentSHA, msg string) string {
	t.Helper()
	tree := runGitFixture(t, repoDir, "write-tree")
	args := []string{"commit-tree", tree, "-m", msg}
	if parentSHA != "" {
		args = append(args, "-p", parentSHA)
	}
	sha := runGitFixture(t, repoDir, args...)
	runGitFixture(t, repoDir, "update-ref", "HEAD", sha)
	return sha
}

type renameCaseSpec struct {
	name           string
	wantStatus     map[string][2]string
	wantCommitPath string
	wantCommitKind string
	wantCommitOld  string
	wantLineCounts bool
	filterPath     string
}

func TestRenameVisibilityAndCopyAcrossStatusAndCommitFiles(t *testing.T) {
	body := strings.Repeat("common stable line for rename detection\n", 12)
	cases := []renameCaseSpec{
		{
			name:           "move_in",
			wantStatus:     map[string][2]string{"arrived.txt": {"R", ""}},
			wantCommitPath: "arrived.txt",
			wantCommitKind: "R",
			wantLineCounts: true,
			filterPath:     "arrived.txt",
		},
		{
			name:           "move_out",
			wantStatus:     map[string][2]string{"departed.txt": {"D", ""}},
			wantCommitPath: "departed.txt",
			wantCommitKind: "D",
			wantLineCounts: false,
			filterPath:     "departed.txt",
		},
		{
			name:           "move_within",
			wantStatus:     map[string][2]string{"renamed.txt": {"R", ""}},
			wantCommitPath: "renamed.txt",
			wantCommitKind: "R",
			wantCommitOld:  "before.txt",
			wantLineCounts: true,
			filterPath:     "renamed.txt",
		},
		{
			name:           "copy_out",
			wantStatus:     map[string][2]string{"kept.txt": {"M", ""}},
			wantCommitPath: "kept.txt",
			wantCommitKind: "M",
			wantLineCounts: true,
			filterPath:     "kept.txt",
		},
		{
			name:           "edited_move_out",
			wantStatus:     map[string][2]string{"edited_out.txt": {"D", ""}},
			wantCommitPath: "edited_out.txt",
			wantCommitKind: "D",
			wantLineCounts: false,
			filterPath:     "edited_out.txt",
		},
	}

	for _, layout := range []string{"repo_root", "subfolder"} {
		for _, tc := range cases {
			t.Run(layout+"/"+tc.name, func(t *testing.T) {
				runRenameVisibilityCase(t, layout, body, tc)
			})
		}
	}
}

func runRenameVisibilityCase(t *testing.T, layout, body string, tc renameCaseSpec) {
	t.Helper()
	repoDir := t.TempDir()
	runGitFixture(t, repoDir, "init")

	rootDir := repoDir
	visPrefix := ""
	outPrefix := "hidden/"
	var pathVisible func(string) bool
	if layout == "subfolder" {
		rootDir = filepath.Join(repoDir, "sub")
		visPrefix = "sub/"
		outPrefix = "outside/"
	} else {
		pathVisible = func(rel string) bool {
			return !strings.HasPrefix(rel, "hidden/")
		}
	}

	writeFixtureFile(t, filepath.Join(repoDir, visPrefix+"seed.txt"), []byte("seed\n"))
	switch tc.name {
	case "move_in":
		writeFixtureFile(t, filepath.Join(repoDir, outPrefix+"src.txt"), []byte(body))
	case "move_out":
		writeFixtureFile(t, filepath.Join(repoDir, visPrefix+"departed.txt"), []byte(body))
	case "move_within":
		writeFixtureFile(t, filepath.Join(repoDir, visPrefix+"before.txt"), []byte(body))
	case "copy_out":
		writeFixtureFile(t, filepath.Join(repoDir, visPrefix+"kept.txt"), []byte(body))
	case "edited_move_out":
		writeFixtureFile(t, filepath.Join(repoDir, visPrefix+"edited_out.txt"), []byte(body))
	}
	runGitFixture(t, repoDir, "add", "-A")
	runGitFixture(t, repoDir, "commit", "-m", "base")

	switch tc.name {
	case "move_in":
		runGitFixture(t, repoDir, "mv", outPrefix+"src.txt", visPrefix+"arrived.txt")
	case "move_out":
		testutil.FailErr(t, "mkdir out", os.MkdirAll(filepath.Join(repoDir, outPrefix), 0o750))
		runGitFixture(t, repoDir, "mv", visPrefix+"departed.txt", outPrefix+"gone.txt")
	case "move_within":
		runGitFixture(t, repoDir, "mv", visPrefix+"before.txt", visPrefix+"renamed.txt")
	case "copy_out":
		writeFixtureFile(t, filepath.Join(repoDir, outPrefix+"copied.txt"), []byte(body))
		// Git considers a modified source for copy detection with -C.
		writeFixtureFile(t, filepath.Join(repoDir, visPrefix+"kept.txt"), []byte(body+"new line\n"))
		runGitFixture(t, repoDir, "add", visPrefix+"kept.txt", outPrefix+"copied.txt")
	case "edited_move_out":
		testutil.FailErr(t, "mkdir out", os.MkdirAll(filepath.Join(repoDir, outPrefix), 0o750))
		runGitFixture(t, repoDir, "mv", visPrefix+"edited_out.txt", outPrefix+"edited_gone.txt")
		writeFixtureFile(t, filepath.Join(repoDir, outPrefix+"edited_gone.txt"), []byte(body+"extra line 1\nextra line 2\n"))
	}

	reader := gitrelations.NewReader(gitrelations.Config{
		RootID:      "root-1",
		RootDir:     rootDir,
		PathVisible: pathVisible,
	})

	assertStatusMatches := func(req recordrelations.Request) {
		rows, gaps, err := reader.Status(t.Context(), req)
		testutil.FailErr(t, "Status", err)
		if len(gaps) != 0 {
			t.Fatalf("Status gaps = %+v, want none", gaps)
		}
		if len(rows) != len(tc.wantStatus) {
			t.Fatalf("Status rows = %+v, want %+v", rows, tc.wantStatus)
		}
		for _, row := range rows {
			want, ok := tc.wantStatus[row.Path]
			if !ok || row.IndexStatus != want[0] || row.WorktreeStatus != want[1] {
				t.Fatalf("Status row %+v, want %v", row, want)
			}
		}
	}
	assertStatusMatches(recordrelations.Request{})
	assertStatusMatches(recordrelations.Request{Equal: map[string]any{"path": tc.filterPath}})

	if tc.name == "edited_move_out" {
		runGitFixture(t, repoDir, "add", outPrefix+"edited_gone.txt")
	}
	runGitFixture(t, repoDir, "commit", "-m", tc.name)
	commitSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	if tc.name == "copy_out" {
		// Confirm Git classified the pair as a copy before hiding its destination.
		full := gitrelations.NewReader(gitrelations.Config{RootID: "repo", RootDir: repoDir})
		rows, gaps, err := full.CommitFiles(t.Context(), recordrelations.Request{
			Equal: map[string]any{"sha": commitSHA, "path": outPrefix + "copied.txt"},
		})
		testutil.FailErr(t, "read copied file", err)
		if len(gaps) != 0 || len(rows) != 1 || rows[0].Path != outPrefix+"copied.txt" ||
			rows[0].Status != "C" || rows[0].OldPath == nil || *rows[0].OldPath != visPrefix+"kept.txt" {
			t.Fatalf("want copy from %skept.txt, got rows %+v gaps %+v", visPrefix, rows, gaps)
		}
	}

	assertCommitMatches := func(req recordrelations.Request) {
		rows, gaps, err := reader.CommitFiles(t.Context(), req)
		testutil.FailErr(t, "CommitFiles", err)
		if len(gaps) != 0 {
			t.Fatalf("CommitFiles gaps = %+v, want none", gaps)
		}
		if len(rows) != 1 {
			t.Fatalf("CommitFiles rows = %+v, want 1 row for %q", rows, tc.wantCommitPath)
		}
		got := rows[0]
		if got.Path != tc.wantCommitPath || got.Status != tc.wantCommitKind {
			t.Fatalf("CommitFiles row = %+v, want path=%q status=%q", got, tc.wantCommitPath, tc.wantCommitKind)
		}
		gotOld := ""
		if got.OldPath != nil {
			gotOld = *got.OldPath
		}
		if gotOld != tc.wantCommitOld {
			t.Fatalf("CommitFiles OldPath = %q, want %q", gotOld, tc.wantCommitOld)
		}
		if tc.wantLineCounts && (got.Added == nil || got.Deleted == nil) {
			t.Fatalf("CommitFiles row missing line counts: %+v", got)
		}
		if tc.name == "copy_out" && (*got.Added != 1 || *got.Deleted != 0) {
			t.Fatalf("source edits: added %d, deleted %d", *got.Added, *got.Deleted)
		}
		if !tc.wantLineCounts && (got.Added != nil || got.Deleted != nil) {
			t.Fatalf("CommitFiles row leaked line counts from invisible destination: %+v", got)
		}
	}
	assertCommitMatches(recordrelations.Request{Equal: map[string]any{"sha": commitSHA}})
	assertCommitMatches(recordrelations.Request{Equal: map[string]any{"sha": commitSHA, "path": tc.filterPath}})
}

func TestStatusWorktreeRenameOutEmitsWorktreeDeletion(t *testing.T) {
	repoDir := t.TempDir()
	runGitFixture(t, repoDir, "init")
	writeFixtureFile(t, filepath.Join(repoDir, "a.txt"), []byte("hello\n"))
	runGitFixture(t, repoDir, "add", "a.txt")
	runGitFixture(t, repoDir, "commit", "-m", "base")

	reader := gitrelations.NewReader(gitrelations.Config{
		RootID:      "root-1",
		RootDir:     repoDir,
		PathVisible: func(rel string) bool { return rel != "hidden.txt" },
		RunGit: func(_ context.Context, _ string, _ []string, dst io.Writer) (int, error) {
			_, err := io.WriteString(dst, " R hidden.txt\x00a.txt\x00")
			return 0, err
		},
	})
	rows, gaps, err := reader.Status(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "Status", err)
	if len(gaps) != 0 {
		t.Fatalf("gaps = %+v, want none", gaps)
	}
	if len(rows) != 1 || rows[0].Path != "a.txt" || rows[0].IndexStatus != "" || rows[0].WorktreeStatus != "D" {
		t.Fatalf("rows = %+v, want worktree deletion for a.txt", rows)
	}
}

func TestUnnameableBackslashAndInvalidUTF8ReportedAcrossReaders(t *testing.T) {
	body := strings.Repeat("rename content for unnameable path test\n", 12)
	for _, layout := range []string{"repo_root", "subfolder"} {
		for _, badName := range []string{`has\backslash.txt`, "bad\xffutf8.txt"} {
			t.Run(layout+"/"+badName, func(t *testing.T) {
				runUnnameablePathCase(t, layout, badName, body)
			})
		}
	}
}

func runUnnameablePathCase(t *testing.T, layout, badName, body string) {
	t.Helper()
	repoDir := t.TempDir()
	runGitFixture(t, repoDir, "init")

	rootDir := repoDir
	prefix := ""
	if layout == "subfolder" {
		rootDir = filepath.Join(repoDir, "sub")
		prefix = "sub/"
	}
	writeFixtureFile(t, filepath.Join(repoDir, prefix+"good.txt"), []byte(body))
	runGitFixture(t, repoDir, "add", "-A")
	runGitFixture(t, repoDir, "commit", "-m", "base")
	baseSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	blob := hashFixtureBlob(t, repoDir, body)
	// Rename visible good.txt -> unnameable badName in the index via update-index.
	runGitFixture(t, repoDir, "update-index", "--force-remove", prefix+"good.txt")
	testutil.FailErr(t, "remove good.txt from worktree", os.Remove(filepath.Join(repoDir, prefix+"good.txt")))
	runGitFixture(t, repoDir, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+prefix+badName)

	reader := gitrelations.NewReader(gitrelations.Config{
		RootID:      "root-1",
		RootDir:     rootDir,
		PathVisible: utf8.ValidString,
	})

	// Unfiltered status: good.txt appears as index deletion AND unnameable destination is counted as a gap.
	statusRows, statusGaps, err := reader.Status(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "Status rename to unnameable", err)
	if len(statusGaps) == 0 || statusGaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
		t.Fatalf("Status gaps = %+v, want ReasonLedgerUnavailable", statusGaps)
	}
	foundGoodDel := false
	for _, row := range statusRows {
		if row.Path == "good.txt" && row.IndexStatus == "D" {
			foundGoodDel = true
		}
		if !utf8.ValidString(row.Path) || strings.Contains(row.Path, `\`) {
			t.Fatalf("Status emitted unnameable path %q", row.Path)
		}
	}
	if !foundGoodDel {
		t.Fatalf("Status rows = %+v, want index deletion for good.txt", statusRows)
	}

	// Querying the unnameable path directly reports a gap.
	_, filterStatusGaps, err := reader.Status(t.Context(), recordrelations.Request{Equal: map[string]any{"path": badName}})
	testutil.FailErr(t, "Status filter unnameable", err)
	if len(filterStatusGaps) == 0 || filterStatusGaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
		t.Fatalf("Status filter unnameable gaps = %+v, want ReasonLedgerUnavailable", filterStatusGaps)
	}

	// Commit rename good.txt -> badName and verify CommitFiles.
	renameOutSHA := commitIndexTree(t, repoDir, baseSHA, "rename to unnameable")
	cfOut, cfOutGaps, err := reader.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": renameOutSHA}})
	testutil.FailErr(t, "CommitFiles rename to unnameable", err)
	if len(cfOutGaps) == 0 || cfOutGaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
		t.Fatalf("CommitFiles rename-out gaps = %+v, want ReasonLedgerUnavailable", cfOutGaps)
	}
	if len(cfOut) != 1 || cfOut[0].Path != "good.txt" || cfOut[0].Status != "D" || cfOut[0].Added != nil || cfOut[0].Deleted != nil {
		t.Fatalf("CommitFiles rename-out rows = %+v, want D for good.txt without line counts", cfOut)
	}

	// A filter on the visible end keeps the missing destination in the
	// count. An unrelated path must not reveal that the change happened.
	for _, filter := range []any{"good.txt", "other.txt", 42} {
		req := recordrelations.Request{Equal: map[string]any{"path": filter, "sha": renameOutSHA}}
		files, gaps, err := reader.CommitFiles(t.Context(), req)
		testutil.FailErr(t, "filter commit files", err)
		if filter == "good.txt" {
			if len(files) != 1 || len(gaps) != 1 || gaps[0].Count != 1 {
				t.Fatalf("visible rename source: files %+v, gaps %+v", files, gaps)
			}
		} else if len(files) != 0 || len(gaps) != 0 {
			t.Fatalf("unmatched path %v: files %+v, gaps %+v", filter, files, gaps)
		}
	}

	// Querying unnameable path directly in CommitFiles also reports a gap.
	_, cfFilterGaps, err := reader.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"path": badName}})
	testutil.FailErr(t, "CommitFiles filter unnameable", err)
	if len(cfFilterGaps) == 0 || cfFilterGaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
		t.Fatalf("CommitFiles filter unnameable gaps = %+v, want ReasonLedgerUnavailable", cfFilterGaps)
	}

	// Rename back badName -> returned.txt: visible destination row emitted, unnameable source still counted as a gap.
	runGitFixture(t, repoDir, "update-index", "--force-remove", prefix+badName)
	runGitFixture(t, repoDir, "update-index", "--add", "--cacheinfo", "100644,"+blob+","+prefix+"returned.txt")
	renameInSHA := commitIndexTree(t, repoDir, renameOutSHA, "rename from unnameable")

	cfIn, cfInGaps, err := reader.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": renameInSHA}})
	testutil.FailErr(t, "CommitFiles rename from unnameable", err)
	if len(cfInGaps) == 0 || cfInGaps[0].Reason != recordrelations.ReasonLedgerUnavailable {
		t.Fatalf("CommitFiles rename-in gaps = %+v, want ReasonLedgerUnavailable", cfInGaps)
	}
	if len(cfIn) != 1 || cfIn[0].Path != "returned.txt" || cfIn[0].Status != "R" || cfIn[0].OldPath != nil {
		t.Fatalf("CommitFiles rename-in rows = %+v, want R for returned.txt with nil OldPath", cfIn)
	}
}
