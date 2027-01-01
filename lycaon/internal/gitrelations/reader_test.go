package gitrelations_test

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
)

func runGitFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	opts := gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Identity: &gitexec.Identity{
			Name:      "Fixture Author",
			Email:     "fixture@example.com",
			Timestamp: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		},
		ExtraConfig: []string{"init.defaultBranch=main"},
	}
	out, code, err := gitexec.Run(t.Context(), dir, args, opts)
	testutil.FailErr(t, "git "+strings.Join(args, " "), err)
	if code != 0 {
		t.Fatalf("git %s exited %d: %s", strings.Join(args, " "), code, string(out))
	}
	return strings.TrimSpace(string(out))
}

func writeFixtureFile(t *testing.T, path string, data []byte) {
	t.Helper()
	testutil.FailErr(t, "mkdir "+filepath.Dir(path), os.MkdirAll(filepath.Dir(path), 0o750))
	testutil.FailErr(t, "write "+path, os.WriteFile(path, data, 0o600))
}

// historyFixture is a repository with a rename, a binary file, a merge and
// uncommitted work.
type historyFixture struct {
	repoDir                          string
	initialSHA, featureSHA, mergeSHA string
}

func newHistoryFixture(t *testing.T) historyFixture {
	t.Helper()
	f := historyFixture{repoDir: t.TempDir()}
	runGitFixture(t, f.repoDir, "init")

	writeFixtureFile(t, filepath.Join(f.repoDir, "app.txt"), []byte("line1\nline2\nline3\nline4\n"))
	writeFixtureFile(t, filepath.Join(f.repoDir, "logo.bin"), []byte{0x00, 0x01, 0x02, 0x03, 0xff})
	writeFixtureFile(t, filepath.Join(f.repoDir, "sub", "keep.txt"), []byte("sub initial\n"))
	writeFixtureFile(t, filepath.Join(f.repoDir, "sub", "secret.txt"), []byte("hidden content\n"))
	runGitFixture(t, f.repoDir, "add", ".")
	runGitFixture(t, f.repoDir, "commit", "-m", "initial\x1ecommit")
	f.initialSHA = runGitFixture(t, f.repoDir, "rev-parse", "HEAD")

	runGitFixture(t, f.repoDir, "checkout", "-b", "feature")
	runGitFixture(t, f.repoDir, "mv", "app.txt", "renamed.txt")
	writeFixtureFile(t, filepath.Join(f.repoDir, "sub", "keep.txt"), []byte("sub initial\nfeature line\n"))
	runGitFixture(t, f.repoDir, "add", ".")
	runGitFixture(t, f.repoDir, "commit", "-m", "rename and edit on feature")
	f.featureSHA = runGitFixture(t, f.repoDir, "rev-parse", "HEAD")

	runGitFixture(t, f.repoDir, "checkout", "main")
	writeFixtureFile(t, filepath.Join(f.repoDir, "main_only.txt"), []byte("main side\n"))
	runGitFixture(t, f.repoDir, "add", "main_only.txt")
	runGitFixture(t, f.repoDir, "commit", "-m", "main side commit")
	runGitFixture(t, f.repoDir, "merge", "--no-ff", "feature", "-m", "merge feature")
	f.mergeSHA = runGitFixture(t, f.repoDir, "rev-parse", "HEAD")

	// One staged change, one unstaged change and one untracked file.
	writeFixtureFile(t, filepath.Join(f.repoDir, "main_only.txt"), []byte("main side\nstaged\n"))
	runGitFixture(t, f.repoDir, "add", "main_only.txt")
	writeFixtureFile(t, filepath.Join(f.repoDir, "sub", "keep.txt"), []byte("sub initial\nfeature line\nunstaged\n"))
	writeFixtureFile(t, filepath.Join(f.repoDir, "untracked.txt"), []byte("new\n"))
	return f
}

// reader withholds sub/secret.txt, which also has an editor draft.
func (f historyFixture) reader() *gitrelations.Reader {
	return gitrelations.NewReader(gitrelations.Config{
		RootID:  "root-main",
		RootDir: f.repoDir,
		PathVisible: func(rel string) bool {
			return rel != "sub/secret.txt"
		},
		DraftPaths: func(context.Context) (map[string]bool, error) {
			return map[string]bool{
				"renamed.txt":    true,
				"main_only.txt":  true,
				"sub/secret.txt": true,
			}, nil
		},
	})
}

func TestCommitsDescribeMergesAndKeepSubjectsVerbatim(t *testing.T) {
	f := newHistoryFixture(t)
	commits, gaps, err := f.reader().Commits(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read commits", err)
	if len(gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", gaps)
	}
	if len(commits) != 4 {
		t.Fatalf("commits = %d, want 4", len(commits))
	}
	if commits[0].Sha != f.mergeSHA || commits[0].ParentCount != 2 || commits[0].FirstParent == nil || commits[0].RootId != "root-main" || !commits[0].RowUntrusted {
		t.Fatalf("merge commit row mismatch: %+v", commits[0])
	}
	// The subject holds 0x1e, which frames records.
	var sawRS bool
	for _, c := range commits {
		if c.Sha == f.initialSHA && c.Subject == "initial\x1ecommit" {
			sawRS = true
		}
	}
	if !sawRS {
		t.Fatalf("0x1e subject not preserved verbatim: %+v", commits)
	}
}

func TestCommitFilesShowRenamesAndBinariesWithoutHiddenPaths(t *testing.T) {
	f := newHistoryFixture(t)
	r := f.reader()
	initFiles, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": f.initialSHA}})
	testutil.FailErr(t, "read initial commit files", err)
	byPath := map[string]recordrelations.GitCommitFilesRow{}
	for _, f := range initFiles {
		byPath[f.Path] = f
	}
	if _, hidden := byPath["sub/secret.txt"]; hidden {
		t.Fatal("hidden path sub/secret.txt leaked into git_commit_files")
	}
	binRow, ok := byPath["logo.bin"]
	if !ok || binRow.Added != nil || binRow.Deleted != nil || binRow.Status != "A" {
		t.Fatalf("binary row mismatch: %+v", binRow)
	}

	featFiles, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": f.featureSHA}})
	testutil.FailErr(t, "read feature commit files", err)
	var sawRename bool
	for _, f := range featFiles {
		if f.Path == "renamed.txt" {
			sawRename = true
			if f.Status != "R" || f.OldPath == nil || *f.OldPath != "app.txt" {
				t.Fatalf("rename row mismatch: %+v", f)
			}
		}
	}
	if !sawRename {
		t.Fatalf("expected rename row for renamed.txt, got %+v", featFiles)
	}
}

func TestStatusJoinsUncommittedWorkWithVisibleDrafts(t *testing.T) {
	f := newHistoryFixture(t)
	statusRows, _, err := f.reader().Status(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read status", err)
	statusByPath := map[string]recordrelations.GitStatusRow{}
	for _, s := range statusRows {
		statusByPath[s.Path] = s
	}
	if _, hidden := statusByPath["sub/secret.txt"]; hidden {
		t.Fatal("hidden draft leaked into git_status")
	}
	if got := statusByPath["main_only.txt"]; got.IndexStatus != "M" || got.HasEditorDraft != 1 {
		t.Fatalf("main_only.txt status mismatch: %+v", got)
	}
	if got := statusByPath["renamed.txt"]; got.IndexStatus != "" || got.WorktreeStatus != "" || got.HasEditorDraft != 1 {
		t.Fatalf("clean draft renamed.txt mismatch: %+v", got)
	}
	if got := statusByPath["untracked.txt"]; got.IndexStatus != "?" || got.WorktreeStatus != "?" {
		t.Fatalf("untracked.txt mismatch: %+v", got)
	}
}

// A watch looks again when its repository is written, so a look that writes there
// would order the next one for ever.
func TestReadingARepositoryWritesNothingInIt(t *testing.T) {
	f := newHistoryFixture(t)
	// Git offers to store what it found out about a file whose time has changed.
	testutil.FailErr(t, "touch an unchanged file", os.Chtimes(filepath.Join(f.repoDir, "renamed.txt"), time.Unix(1, 0), time.Unix(1, 0)))
	contents := func() map[string]string {
		t.Helper()
		files := map[string]string{}
		testutil.FailErr(t, "read the repository", filepath.WalkDir(filepath.Join(f.repoDir, ".git"), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			files[path] = string(data)
			return err
		}))
		return files
	}
	var readers recordrelations.Readers
	f.reader().Bind(&readers)
	before, read := contents(), 0
	for _, relation := range recordrelations.All() {
		_, _, err := readers.ReadRows(t.Context(), relation.Name, recordrelations.Request{})
		if errors.Is(err, recordrelations.ErrNoReader) {
			continue
		}
		testutil.FailErr(t, "read "+string(relation.Name), err)
		read++
		for path, now := range contents() {
			if now != before[path] {
				t.Errorf("reading %s wrote %s", relation.Name, path)
			}
		}
	}
	if read == 0 {
		t.Fatal("nothing was read")
	}
}

func TestRefsMarkTheCheckedOutBranch(t *testing.T) {
	f := newHistoryFixture(t)
	refs, _, err := f.reader().Refs(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read refs", err)
	refByName := map[string]recordrelations.GitRefsRow{}
	for _, ref := range refs {
		refByName[ref.Name] = ref
	}
	if got := refByName["refs/heads/main"]; got.Kind != "branch" || got.IsHead != 1 || got.Sha != f.mergeSHA {
		t.Fatalf("refs/heads/main mismatch: %+v", got)
	}
	if got := refByName["refs/heads/feature"]; got.Kind != "branch" || got.IsHead != 0 || got.Sha != f.featureSHA {
		t.Fatalf("refs/heads/feature mismatch: %+v", got)
	}
}

func TestSubdirectoryRootReportsPathsBelowIt(t *testing.T) {
	f := newHistoryFixture(t)
	subDir := filepath.Join(f.repoDir, "sub")
	r := gitrelations.NewReader(gitrelations.Config{
		RootID:  "root-sub",
		RootDir: subDir,
	})
	files, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": f.featureSHA}})
	testutil.FailErr(t, "read sub commit files", err)
	if len(files) != 1 || files[0].Path != "keep.txt" || files[0].RootId != "root-sub" {
		t.Fatalf("subdirectory commit files mismatch: %+v", files)
	}
	statusRows, _, err := r.Status(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read sub status", err)
	if len(statusRows) != 1 || statusRows[0].Path != "keep.txt" || statusRows[0].WorktreeStatus != "M" {
		t.Fatalf("subdirectory status mismatch: %+v", statusRows)
	}
}

func TestDetachedHeadIsReportedAsAHeadRef(t *testing.T) {
	detachedDir := t.TempDir()
	runGitFixture(t, detachedDir, "init")
	writeFixtureFile(t, filepath.Join(detachedDir, "a.txt"), []byte("hello\n"))
	runGitFixture(t, detachedDir, "add", "a.txt")
	runGitFixture(t, detachedDir, "commit", "-m", "one")
	sha := runGitFixture(t, detachedDir, "rev-parse", "HEAD")
	runGitFixture(t, detachedDir, "checkout", "--detach", sha)

	r := gitrelations.NewReader(gitrelations.Config{RootID: "root-det", RootDir: detachedDir})
	refs, _, err := r.Refs(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "read detached refs", err)
	var sawHead bool
	for _, ref := range refs {
		if ref.Name == "HEAD" && ref.Kind == "head" && ref.IsHead == 1 && ref.Sha == sha {
			sawHead = true
		}
	}
	if !sawHead {
		t.Fatalf("expected detached HEAD ref row, got %+v", refs)
	}
}

func TestRootOutsideARepositoryIsEmptyWithoutRunningGit(t *testing.T) {
	plainDir := t.TempDir()
	writeFixtureFile(t, filepath.Join(plainDir, "readme.txt"), []byte("plain\n"))
	var calls atomic.Int32
	r := gitrelations.NewReader(gitrelations.Config{
		RootID:  "root-plain",
		RootDir: plainDir,
		RunGit: func(context.Context, string, []string, io.Writer) (int, error) {
			calls.Add(1)
			return 1, errors.New("unexpected git invocation")
		},
	})
	commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "non-repo commits", err)
	files, _, err := r.CommitFiles(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "non-repo commit files", err)
	refs, _, err := r.Refs(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "non-repo refs", err)
	status, _, err := r.Status(t.Context(), recordrelations.Request{})
	testutil.FailErr(t, "non-repo status", err)
	if len(commits) != 0 || len(files) != 0 || len(refs) != 0 || len(status) != 0 || len(gaps) != 0 {
		t.Fatalf("expected empty non-repo results, got commits=%d files=%d refs=%d status=%d gaps=%d",
			len(commits), len(files), len(refs), len(status), len(gaps))
	}
	if calls.Load() != 0 {
		t.Fatalf("non-repo executed %d git commands, want 0", calls.Load())
	}
}
