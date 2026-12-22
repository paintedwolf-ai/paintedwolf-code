package gitrelations_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrelations"
	"github.com/lycaon/lycaon/internal/howl/shell"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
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

func TestFixtureRepositoryDemonstrations(t *testing.T) {
	repoDir := t.TempDir()
	runGitFixture(t, repoDir, "init")

	// Initial commit with text file, binary file, and subdirectory file.
	writeFixtureFile(t, filepath.Join(repoDir, "app.txt"), []byte("line1\nline2\nline3\nline4\n"))
	writeFixtureFile(t, filepath.Join(repoDir, "logo.bin"), []byte{0x00, 0x01, 0x02, 0x03, 0xff})
	writeFixtureFile(t, filepath.Join(repoDir, "sub", "keep.txt"), []byte("sub initial\n"))
	writeFixtureFile(t, filepath.Join(repoDir, "sub", "secret.txt"), []byte("hidden content\n"))
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "commit", "-m", "initial commit")
	initialSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	// Branch commit: rename app.txt -> renamed.txt and modify sub/keep.txt.
	runGitFixture(t, repoDir, "checkout", "-b", "feature")
	runGitFixture(t, repoDir, "mv", "app.txt", "renamed.txt")
	writeFixtureFile(t, filepath.Join(repoDir, "sub", "keep.txt"), []byte("sub initial\nfeature line\n"))
	runGitFixture(t, repoDir, "add", ".")
	runGitFixture(t, repoDir, "commit", "-m", "rename and edit on feature")
	featureSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	// Main commit + non-fast-forward merge.
	runGitFixture(t, repoDir, "checkout", "main")
	writeFixtureFile(t, filepath.Join(repoDir, "main_only.txt"), []byte("main side\n"))
	runGitFixture(t, repoDir, "add", "main_only.txt")
	runGitFixture(t, repoDir, "commit", "-m", "main side commit")
	runGitFixture(t, repoDir, "merge", "--no-ff", "feature", "-m", "merge feature")
	mergeSHA := runGitFixture(t, repoDir, "rev-parse", "HEAD")

	// Dirty files: staged modification, unstaged modification, untracked file.
	writeFixtureFile(t, filepath.Join(repoDir, "main_only.txt"), []byte("main side\nstaged\n"))
	runGitFixture(t, repoDir, "add", "main_only.txt")
	writeFixtureFile(t, filepath.Join(repoDir, "sub", "keep.txt"), []byte("sub initial\nfeature line\nunstaged\n"))
	writeFixtureFile(t, filepath.Join(repoDir, "untracked.txt"), []byte("new\n"))

	t.Run("root_repo_merges_renames_binary_dirty_drafts_and_visibility", func(t *testing.T) {
		r := gitrelations.NewReader(gitrelations.Config{
			RootID:  "root-main",
			RootDir: repoDir,
			PathVisible: func(rel string) bool {
				return rel != "sub/secret.txt"
			},
			DraftPaths: func(context.Context) (map[string]bool, error) {
				return map[string]bool{
					"renamed.txt":    true, // clean on disk, has editor draft
					"main_only.txt":  true, // dirty + editor draft
					"sub/secret.txt": true, // hidden draft must not appear
				}, nil
			},
		})

		commits, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "read commits", err)
		if len(gaps) != 0 {
			t.Fatalf("unexpected gaps: %+v", gaps)
		}
		if len(commits) != 4 {
			t.Fatalf("commits = %d, want 4", len(commits))
		}
		if commits[0].Sha != mergeSHA || commits[0].ParentCount != 2 || commits[0].FirstParent == nil || commits[0].RootId != "root-main" || !commits[0].RowUntrusted {
			t.Fatalf("merge commit row mismatch: %+v", commits[0])
		}

		// Lazy per-commit file lookup on initial commit: binary has NULL added/deleted, hidden path absent.
		initFiles, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": initialSHA}})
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

		// Rename commit: Git records R with old_path = app.txt.
		featFiles, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": featureSHA}})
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

		// Status: dirty files + editor drafts, hidden draft excluded.
		statusRows, _, err := r.Status(t.Context(), recordrelations.Request{})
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

		// Refs: main is HEAD, feature branch present.
		refs, _, err := r.Refs(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "read refs", err)
		refByName := map[string]recordrelations.GitRefsRow{}
		for _, ref := range refs {
			refByName[ref.Name] = ref
		}
		if got := refByName["refs/heads/main"]; got.Kind != "branch" || got.IsHead != 1 || got.Sha != mergeSHA {
			t.Fatalf("refs/heads/main mismatch: %+v", got)
		}
		if got := refByName["refs/heads/feature"]; got.Kind != "branch" || got.IsHead != 0 || got.Sha != featureSHA {
			t.Fatalf("refs/heads/feature mismatch: %+v", got)
		}
	})

	t.Run("subdirectory_root_scopes_paths", func(t *testing.T) {
		subDir := filepath.Join(repoDir, "sub")
		r := gitrelations.NewReader(gitrelations.Config{
			RootID:  "root-sub",
			RootDir: subDir,
		})
		files, _, err := r.CommitFiles(t.Context(), recordrelations.Request{Equal: map[string]any{"sha": featureSHA}})
		testutil.FailErr(t, "read sub commit files", err)
		if len(files) != 1 || files[0].Path != "keep.txt" || files[0].RootId != "root-sub" {
			t.Fatalf("subdirectory commit files mismatch: %+v", files)
		}
		statusRows, _, err := r.Status(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "read sub status", err)
		if len(statusRows) != 1 || statusRows[0].Path != "keep.txt" || statusRows[0].WorktreeStatus != "M" {
			t.Fatalf("subdirectory status mismatch: %+v", statusRows)
		}
	})

	t.Run("detached_head_emits_head_ref", func(t *testing.T) {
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
	})

	t.Run("non_repo_root_returns_empty_without_git_work", func(t *testing.T) {
		plainDir := t.TempDir()
		writeFixtureFile(t, filepath.Join(plainDir, "readme.txt"), []byte("plain\n"))
		var calls atomic.Int32
		r := gitrelations.NewReader(gitrelations.Config{
			RootID:  "root-plain",
			RootDir: plainDir,
			RunGit: func(context.Context, string, []string) ([]byte, int, error) {
				calls.Add(1)
				return nil, 1, errors.New("unexpected git invocation")
			},
		})
		if r.IsRepository() {
			t.Fatal("expected IsRepository() == false for non-repo directory")
		}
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
	})
}

func TestInvariantsAndControls(t *testing.T) {
	t.Run("query_without_git_relation_does_zero_git_work", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		writeFixtureFile(t, filepath.Join(repoDir, "a.txt"), []byte("a\n"))
		runGitFixture(t, repoDir, "add", "a.txt")
		runGitFixture(t, repoDir, "commit", "-m", "init")

		var calls atomic.Int32
		gitReader := gitrelations.NewReader(gitrelations.Config{
			RootID:  "root-a",
			RootDir: repoDir,
			RunGit: func(ctx context.Context, dir string, args []string) ([]byte, int, error) {
				calls.Add(1)
				out, code, err := gitexec.Run(ctx, dir, args, gitexec.Opts{Profile: gitexec.ProfileHermetic, Offline: true})
				return out, code, err
			},
		})
		readers := &recordrelations.Readers{}
		gitReader.Bind(readers)

		broker := &testRootBroker{
			roots: map[string]*testRootEntry{
				"root.db": {rootID: "root-a", readers: readers, hasGitRepo: true},
			},
		}
		var stdout, stderr bytes.Buffer
		res, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT 1"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "non-git query", err)
		if res.Status != 0 || calls.Load() != 0 {
			t.Fatalf("non-git query status=%d gitCalls=%d, want status=0 gitCalls=0", res.Status, calls.Load())
		}
		// Control: querying git_commits runs Git work and marks untrusted when subject is read.
		stdout.Reset()
		res, err = shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT sha, subject FROM git_commits"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "git query control", err)
		if res.Status != 0 || calls.Load() == 0 || !res.Untrusted {
			t.Fatalf("git query control status=%d gitCalls=%d untrusted=%t", res.Status, calls.Load(), res.Untrusted)
		}
		// Reading sha without subject must NOT mark untrusted.
		stdout.Reset()
		res, err = shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT sha FROM git_commits"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "git sha-only query", err)
		if res.Status != 0 || res.Untrusted {
			t.Fatalf("sha-only query status=%d untrusted=%t, want status=0 untrusted=false", res.Status, res.Untrusted)
		}
	})

	t.Run("shallow_clone_reports_shallow_history_gap_and_control", func(t *testing.T) {
		originDir := t.TempDir()
		runGitFixture(t, originDir, "init")
		writeFixtureFile(t, filepath.Join(originDir, "f.txt"), []byte("1\n"))
		runGitFixture(t, originDir, "add", "f.txt")
		runGitFixture(t, originDir, "commit", "-m", "first")
		writeFixtureFile(t, filepath.Join(originDir, "f.txt"), []byte("2\n"))
		runGitFixture(t, originDir, "add", "f.txt")
		runGitFixture(t, originDir, "commit", "-m", "second")

		shallowDir := filepath.Join(t.TempDir(), "clone")
		runGitFixture(t, filepath.Dir(shallowDir), "clone", "--depth=1", "file://"+originDir, shallowDir)

		r := gitrelations.NewReader(gitrelations.Config{RootID: "root-shallow", RootDir: shallowDir})
		_, gaps, err := r.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "shallow commits", err)
		if len(gaps) != 1 || gaps[0].Reason != gitrelations.ReasonShallowHistory {
			t.Fatalf("shallow clone gaps = %+v, want [%s]", gaps, gitrelations.ReasonShallowHistory)
		}

		// Control: full clone reports no shallow_history gap.
		full := gitrelations.NewReader(gitrelations.Config{RootID: "root-full", RootDir: originDir})
		_, fullGaps, err := full.Commits(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "full commits", err)
		if len(fullGaps) != 0 {
			t.Fatalf("full clone control gaps = %+v, want empty", fullGaps)
		}
	})

	t.Run("commit_files_work_budget_stop_and_narrowing_control", func(t *testing.T) {
		repoDir := t.TempDir()
		runGitFixture(t, repoDir, "init")
		var lastSHA string
		for i := range 5 {
			writeFixtureFile(t, filepath.Join(repoDir, "f.txt"), []byte(strings.Repeat("x", i+1)+"\n"))
			runGitFixture(t, repoDir, "add", "f.txt")
			runGitFixture(t, repoDir, "commit", "-m", "commit")
			lastSHA = runGitFixture(t, repoDir, "rev-parse", "HEAD")
		}

		bounded := gitrelations.NewReader(gitrelations.Config{
			RootID:             "root-budget",
			RootDir:            repoDir,
			MaxCommitFilesWork: 2,
		})
		readers := &recordrelations.Readers{}
		bounded.Bind(readers)
		broker := &testRootBroker{
			roots: map[string]*testRootEntry{
				"root.db": {rootID: "root-budget", readers: readers, hasGitRepo: true},
			},
		}

		// Full scan exceeds budget -> typed BudgetExceeded stop.
		var stdout, stderr bytes.Buffer
		_, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT root_id, sha, path FROM git_commit_files"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		if shell.Kind(err) != shell.BudgetExceeded {
			t.Fatalf("full scan error kind = %q (%v), want %q", shell.Kind(err), err, shell.BudgetExceeded)
		}

		// Narrowed query pinning sha succeeds lazily within budget.
		stdout.Reset()
		res, err := shell.Run(t.Context(), shell.Invocation{
			Args:   []string{"-readonly", "root.db", "SELECT root_id, sha, path FROM git_commit_files WHERE sha = '" + lastSHA + "'"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "narrowed sha query", err)
		if res.Status != 0 || !strings.Contains(stdout.String(), "root-budget|"+lastSHA+"|f.txt") {
			t.Fatalf("narrowed query status=%d out=%q", res.Status, stdout.String())
		}

		// Control: raising budget above commit count lets full scan succeed.
		unbounded := gitrelations.NewReader(gitrelations.Config{
			RootID:             "root-budget",
			RootDir:            repoDir,
			MaxCommitFilesWork: 10,
		})
		rows, _, err := unbounded.CommitFiles(t.Context(), recordrelations.Request{})
		testutil.FailErr(t, "control unbounded scan", err)
		if len(rows) != 5 {
			t.Fatalf("control unbounded scan rows = %d, want 5", len(rows))
		}
	})

	t.Run("two_roots_identical_path_isolation_and_control", func(t *testing.T) {
		dirA := t.TempDir()
		runGitFixture(t, dirA, "init")
		writeFixtureFile(t, filepath.Join(dirA, "shared.txt"), []byte("from A\n"))
		runGitFixture(t, dirA, "add", "shared.txt")
		runGitFixture(t, dirA, "commit", "-m", "commit A")
		shaA := runGitFixture(t, dirA, "rev-parse", "HEAD")

		dirB := t.TempDir()
		runGitFixture(t, dirB, "init")
		writeFixtureFile(t, filepath.Join(dirB, "shared.txt"), []byte("from B\n"))
		runGitFixture(t, dirB, "add", "shared.txt")
		runGitFixture(t, dirB, "commit", "-m", "commit B")
		shaB := runGitFixture(t, dirB, "rev-parse", "HEAD")

		readersA, readersB := &recordrelations.Readers{}, &recordrelations.Readers{}
		gitrelations.NewReader(gitrelations.Config{RootID: "root-a", RootDir: dirA}).Bind(readersA)
		gitrelations.NewReader(gitrelations.Config{RootID: "root-b", RootDir: dirB}).Bind(readersB)

		broker := &testRootBroker{
			roots: map[string]*testRootEntry{
				"a.db": {rootID: "root-a", readers: readersA, hasGitRepo: true},
				"b.db": {rootID: "root-b", readers: readersB, hasGitRepo: true},
			},
		}

		// Joining on (root_id, path) returns 0 cross-root rows.
		var stdout, stderr bytes.Buffer
		res, err := shell.Run(t.Context(), shell.Invocation{
			Args: []string{"-readonly", "a.db",
				"ATTACH 'b.db' AS b; " +
					"SELECT a.root_id, a.sha, b.root_id, b.sha FROM main.git_commit_files a " +
					"JOIN b.git_commit_files b ON a.root_id = b.root_id AND a.path = b.path"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "root-isolated join", err)
		if res.Status != 0 || strings.TrimSpace(stdout.String()) != "" {
			t.Fatalf("root-isolated join produced cross-root rows: status=%d out=%q", res.Status, stdout.String())
		}

		// UNION ALL returns both rows, each carrying its own root_id.
		stdout.Reset()
		res, err = shell.Run(t.Context(), shell.Invocation{
			Args: []string{"-readonly", "a.db",
				"ATTACH 'b.db' AS b; " +
					"SELECT root_id, sha, path FROM main.git_commit_files UNION ALL " +
					"SELECT root_id, sha, path FROM b.git_commit_files ORDER BY root_id"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "two-root union", err)
		want := "root-a|" + shaA + "|shared.txt\nroot-b|" + shaB + "|shared.txt\n"
		if res.Status != 0 || stdout.String() != want {
			t.Fatalf("two-root union got %q, want %q", stdout.String(), want)
		}

		// Control: dropping root_id from the join attributes root-a's commit to root-b's path.
		stdout.Reset()
		res, err = shell.Run(t.Context(), shell.Invocation{
			Args: []string{"-readonly", "a.db",
				"ATTACH 'b.db' AS b; " +
					"SELECT a.root_id, a.sha, b.root_id, b.sha FROM main.git_commit_files a " +
					"JOIN b.git_commit_files b ON a.path = b.path"},
			Stdout: &stdout,
			Stderr: &stderr,
			Broker: broker,
			Budget: testBudget{},
		})
		testutil.FailErr(t, "control drop root_id join", err)
		wantControl := "root-a|" + shaA + "|root-b|" + shaB + "\n"
		if res.Status != 0 || stdout.String() != wantControl {
			t.Fatalf("control join got %q, want %q", stdout.String(), wantControl)
		}
	})
}

type testRootEntry struct {
	rootID     string
	readers    *recordrelations.Readers
	hasGitRepo bool
}

type testRootBroker struct {
	roots map[string]*testRootEntry
}

func (b *testRootBroker) Open(_ context.Context, operand string, _ bool) (*shell.Lease, error) {
	entry, ok := b.roots[operand]
	if !ok {
		return nil, shell.ErrUnknownName
	}
	return &shell.Lease{
		RootID:        entry.rootID,
		ReadOnly:      true,
		New:           true,
		Memory:        true,
		Source:        testStaticSource{rootID: entry.rootID, hasGitRepo: entry.hasGitRepo},
		RecordReaders: entry.readers,
		Validate:      func(context.Context) error { return nil },
		Authorize:     func(context.Context, string) error { return nil },
		Close:         func() error { return nil },
	}, nil
}

func (b *testRootBroker) Guard(_ context.Context, _ []string, publish func() error) error {
	return publish()
}

type testStaticSource struct {
	rootID     string
	hasGitRepo bool
}

func (s testStaticSource) Load(_ context.Context, _ []string) (relation.Snapshot, error) {
	return relation.Snapshot{
		ID: "snap-" + s.rootID,
		Rows: map[string][][]any{
			"snapshot": {{int64(relation.SchemaVersion), "snap-" + s.rootID, s.rootID}},
		},
	}, nil
}

func (s testStaticSource) EditCapabilities(context.Context) ([][]any, error) { return nil, nil }

type testBudget struct{}

func (testBudget) Reserve(context.Context, string, int64) (func(), error) {
	return func() {}, nil
}

var _ graph.GitCapabilityView = (*testCapView)(nil)

type testCapView struct{ hasRepo bool }

func (v *testCapView) HasGitRepository(context.Context) bool { return v.hasRepo }
