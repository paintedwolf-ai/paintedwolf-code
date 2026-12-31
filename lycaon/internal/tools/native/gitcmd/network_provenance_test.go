package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A Git transfer reports its network remotes without credentials, and only
// those: local and loopback repositories are not network sources.
func TestNetworkReadsReportTheirRemotes(t *testing.T) {
	var got []evidence.ExchangeProvenance
	ctx := evidence.WithExchangeProvenanceObserver(context.Background(), func(p evidence.ExchangeProvenance) { got = append(got, p) })
	admitted := admittedRemotes{urls: []string{
		"https://user:token@git.example.test/org/repo.git?x=1#frag",
		"git@ssh.example.test:org/repo.git",
		"/srv/local/repo.git",
		"http://127.0.0.1:9418/repo.git",
	}}
	reportNetworkRead(ctx, admitted, networkRead{wroteStderr: true, trees: []string{"/work/repo"}})
	want := []string{"https://git.example.test/org/repo.git", "ssh://ssh.example.test/org/repo.git"}
	if len(got) != 1 || !got[0].External || !slices.Equal(got[0].ObservedURLs, want) || !got[0].WroteStderr || got[0].WroteStdout || !slices.Equal(got[0].WrittenTrees, []string{"/work/repo"}) {
		t.Fatalf("reported %+v, want remotes %v", got, want)
	}

	got = nil
	reportNetworkRead(ctx, admittedRemotes{urls: []string{"/srv/local/repo.git", "http://localhost:8080/r.git"}}, networkRead{wroteStdout: true})
	if len(got) != 0 {
		t.Fatalf("local transfer reported as a network read: %+v", got)
	}
}

// A Git command reports its repository's object store as what it reads, the
// files it changed from the store, and the files whose content it stored. One
// that moves content makes sure first that origins can be read.
func TestGitCommandsReportWhatTheyMoveBetweenStoreAndFiles(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve temp root", err)
	for _, dir := range []string{".git/objects", ".git/refs", "sub"} {
		testutil.FailErr(t, "create object-store dirs", os.MkdirAll(filepath.Join(root, dir), 0o755))
	}
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	for _, name := range []string{"done.go", "partial.go"} {
		testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(root, name), nil, 0o644))
	}
	store := filepath.Join(root, ".git")
	var reads []string
	var changes []evidence.FileChange
	var unreadable error
	base := evidence.WithContentReadObserver(t.Context(), func(path string) { reads = append(reads, path) })
	base = evidence.WithFileChangeObserver(base, func(...evidence.FileChange) (func(...evidence.FileChange), error) {
		return func(made ...evidence.FileChange) { changes = append(changes, made...) }, unreadable
	})
	result := git.OperationResult{Attempted: true, Changed: []git.ChangedFile{{Path: "done.go", Reviewed: true}, {Path: "partial.go"}, {Path: "gone.go", Reviewed: true, Removed: true}}}
	for command, want := range map[string]struct {
		finished evidence.FileChangeKind
		stores   bool
	}{
		"git restore": {evidence.FileWritten, false},
		"git merge":   {evidence.FileJoined, false},
		"git stash":   {evidence.FileJoined, true},
	} {
		reads, changes = nil, nil
		ctx, err := followObjects(base, command, filepath.Join(root, "sub"))
		testutil.FailErr(t, "follow "+command, err)
		reportPlacedFiles(ctx, result)
		expected := []evidence.FileChange{
			{Kind: want.finished, Path: filepath.Join(root, "done.go"), From: []string{store}},
			{Kind: evidence.FileJoined, Path: filepath.Join(root, "partial.go"), From: []string{store}},
			{Kind: evidence.FileRemoved, Path: filepath.Join(root, "gone.go")},
		}
		if want.stores {
			reportStoredFiles(ctx, []string{"done.go"})
			expected = append(expected, evidence.FileChange{Kind: evidence.FileJoined, Path: store, From: []string{filepath.Join(root, "done.go")}, Folder: true})
		}
		if !slices.Equal(reads, []string{store}) || !reflect.DeepEqual(changes, expected) {
			t.Errorf("%s read %v and changed %+v, want %+v", command, reads, changes, expected)
		}
	}
	reads, changes = nil, nil
	ctx, err := followObjects(base, "git log", root)
	testutil.FailErr(t, "follow git log", err)
	reportPlacedFiles(ctx, result)
	if !slices.Equal(reads, []string{store}) || len(changes) != 0 {
		t.Errorf("git log read %v and changed %+v", reads, changes)
	}
	unreadable = errors.New("origins cannot be read")
	if _, err := followObjects(base, "git merge", root); !errors.Is(err, unreadable) {
		t.Fatalf("git merge goes on without the store's origin: %v", err)
	}
}

// A folder whose Git pointer leads nowhere stops the commands that read its
// repository, and not those that make another one.
func TestABrokenRepositoryStopsOnlyWhatReadsIt(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "write pointer", os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: nowhere\n"), 0o644))
	for _, forms := range []map[string]operandRule{readForms, mutateForms} {
		for name := range forms {
			_, err := followObjects(t.Context(), name, dir)
			if stopped, makes := err != nil, name == "git clone" || name == "git init"; stopped == makes {
				t.Errorf("%s: %v", name, err)
			}
		}
	}
}

func TestSettleOperateEffectCertaintyOnErrorAndFailure(t *testing.T) {
	t.Parallel()
	prep := Prepared{command: &command{spec: toolcontract.CommandSpecification{Name: "git merge"}}}
	cases := []struct {
		name string
		res  git.OperationResult
		err  error
		want toolcontract.EffectCertainty
	}{
		{
			name: "error before attempt is none",
			res:  git.OperationResult{Attempted: false},
			err:  errors.New("precondition"),
			want: toolcontract.EffectNone,
		},
		{
			name: "error after attempt with unreadable final state is unknown",
			res:  git.OperationResult{Attempted: true, AfterObserved: false},
			err:  errors.New("final state unavailable"),
			want: toolcontract.EffectUnknown,
		},
		{
			name: "error after attempt with observed head change is completed",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Before:        git.RepositoryState{Head: "aaa"},
				After:         git.RepositoryState{Head: "bbb"},
			},
			err:  errors.New("record Git history failed"),
			want: toolcontract.EffectCompleted,
		},
		{
			name: "failed status with confirmed unchanged state is none",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Status:        git.OperationFailed,
				ExitCode:      1,
				Before:        git.RepositoryState{Head: "aaa", Branch: "main"},
				After:         git.RepositoryState{Head: "aaa", Branch: "main"},
			},
			want: toolcontract.EffectNone,
		},
		{
			name: "failed status with observed change is completed",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Status:        git.OperationFailed,
				ExitCode:      1,
				Before:        git.RepositoryState{Head: "aaa"},
				After:         git.RepositoryState{Head: "bbb"},
			},
			want: toolcontract.EffectCompleted,
		},
		{
			name: "failed status with observed index-only change is attempted",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Status:        git.OperationFailed,
				ExitCode:      1,
				Before:        git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-before"},
				After:         git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-after"},
			},
			want: toolcontract.EffectAttempted,
		},
		{
			name: "failed status with observed worktree-only change is attempted",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Status:        git.OperationFailed,
				ExitCode:      1,
				Before:        git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-same", Dirty: false},
				After:         git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-same", Dirty: true},
			},
			want: toolcontract.EffectAttempted,
		},
		{
			name: "failed status with observed stash-log-only change is completed",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Status:        git.OperationFailed,
				ExitCode:      1,
				Before:        git.RepositoryState{Head: "aaa", Branch: "main", StashLog: "log-before"},
				After:         git.RepositoryState{Head: "aaa", Branch: "main", StashLog: "log-after"},
			},
			want: toolcontract.EffectCompleted,
		},
		{
			name: "error after attempt with observed index-only change is attempted",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Before:        git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-before"},
				After:         git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-after"},
			},
			err:  errors.New("record Git history failed"),
			want: toolcontract.EffectAttempted,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var stdout, stderr bytes.Buffer
			out := &meteredOutput{w: &stdout}
			got, _ := settleOperate(t.Context(), prep, tc.res, out, &stderr, false, tc.err)
			if got.EffectCertainty != tc.want {
				t.Fatalf("EffectCertainty = %q, want %q", got.EffectCertainty, tc.want)
			}
		})
	}
}

func TestRunRestoreReportsWorktreeProvenanceOnlyWhenPlaced(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	// 1. Worktree restore reports placed file changes through InvokeOwner.
	var changes []evidence.FileChange
	ctx := evidence.WithFileChangeObserver(t.Context(), func(c ...evidence.FileChange) (func(...evidence.FileChange), error) {
		return func(done ...evidence.FileChange) { changes = append(changes, done...) }, nil
	})
	prep := preparePolicyGit(t, h, "git", "restore", "a.txt")
	var stdout, stderr bytes.Buffer
	res, err := prep.InvokeOwner(ctx, h.tc, commandprogram.Streams{Output: &stdout, Error: &stderr})
	testutil.FailErr(t, "worktree restore", err)
	if res.Status != 0 {
		t.Fatalf("worktree restore status = %d, stderr=%q", res.Status, stderr.String())
	}
	wantFile := filepath.Join(h.root, "a.txt")
	if len(changes) != 1 || changes[0].Path != wantFile {
		t.Fatalf("worktree restore changes = %+v, want [%s]", changes, wantFile)
	}

	// 2. Staged-only restore (-S) does not place worktree files, so reports no file changes.
	changes = nil
	ctxStaged := evidence.WithFileChangeObserver(t.Context(), func(c ...evidence.FileChange) (func(...evidence.FileChange), error) {
		return func(done ...evidence.FileChange) { changes = append(changes, done...) }, nil
	})
	prepStaged := preparePolicyGit(t, h, "git", "restore", "-S", "staged.txt")
	stdout.Reset()
	stderr.Reset()
	res, err = prepStaged.InvokeOwner(ctxStaged, h.tc, commandprogram.Streams{Output: &stdout, Error: &stderr})
	testutil.FailErr(t, "staged restore", err)
	if res.Status != 0 {
		t.Fatalf("staged restore status = %d, stderr=%q", res.Status, stderr.String())
	}
	if len(changes) != 0 {
		t.Fatalf("staged-only restore unexpectedly reported file changes: %+v", changes)
	}

	// 3. Failed restore reports no file changes.
	changes = nil
	ctxFail := evidence.WithFileChangeObserver(t.Context(), func(c ...evidence.FileChange) (func(...evidence.FileChange), error) {
		return func(done ...evidence.FileChange) { changes = append(changes, done...) }, nil
	})
	prepFail := preparePolicyGit(t, h, "git", "restore", "nonexistent.txt")
	stdout.Reset()
	stderr.Reset()
	res, _ = prepFail.InvokeOwner(ctxFail, h.tc, commandprogram.Streams{Output: &stdout, Error: &stderr})
	if res.Status == 0 {
		t.Fatalf("failed restore unexpectedly succeeded")
	}
	if len(changes) != 0 {
		t.Fatalf("failed restore unexpectedly reported file changes: %+v", changes)
	}
}

func TestSettleOperateRealRepoIndexOnlyChangesReportAttempted(t *testing.T) {
	t.Parallel()
	prep := Prepared{command: &command{spec: toolcontract.CommandSpecification{Name: "git commit"}}}

	setupPendingMerge := func(t *testing.T) *harness {
		t.Helper()
		h := newEmptyHarness(t)
		h.write("a.txt", "base\n")
		h.git("add", "a.txt")
		h.git("commit", "-q", "-m", "base")
		h.git("checkout", "-q", "-b", "side")
		h.write("side.txt", "from side\n")
		h.git("add", "side.txt")
		h.git("commit", "-q", "-m", "side")
		h.git("checkout", "-q", "main")
		h.git("merge", "--no-ff", "--no-commit", "side")
		return h
	}

	t.Run("touched file with refused commit reports attempted", func(t *testing.T) {
		t.Parallel()
		h := setupPendingMerge(t)
		lockPath := filepath.Join(h.root, ".git", "refs", "heads", "main.lock")
		res, err := git.NewManager().Operate(t.Context(), h.root, git.OperationRequest{
			Kind:   "merge",
			Action: "continue",
			Review: func(context.Context, []git.RestoreFile) error {
				future := time.Now().Add(5 * time.Second)
				if err := os.Chtimes(filepath.Join(h.root, "a.txt"), future, future); err != nil {
					return err
				}
				return os.WriteFile(lockPath, nil, 0o600)
			},
		})
		_ = os.Remove(lockPath)
		testutil.FailErr(t, "operate merge continue", err)
		if !res.Attempted || !res.AfterObserved || res.Status != git.OperationFailed {
			t.Fatalf("unexpected result: attempted=%v afterObserved=%v status=%q diag=%q", res.Attempted, res.AfterObserved, res.Status, res.Diagnostics)
		}
		if res.Before.Index == res.After.Index {
			t.Fatalf("expected index stat refresh to change index digest, before=%q after=%q", res.Before.Index, res.After.Index)
		}
		if res.Before.Head != res.After.Head {
			t.Fatalf("refused commit moved HEAD: before=%q after=%q", res.Before.Head, res.After.Head)
		}
		var stdout, stderr bytes.Buffer
		got, settleErr := settleOperate(t.Context(), prep, res, &meteredOutput{w: &stdout}, &stderr, false, nil)
		testutil.FailErr(t, "settleOperate", settleErr)
		if got.EffectCertainty != toolcontract.EffectAttempted {
			t.Fatalf("EffectCertainty = %q, want %q", got.EffectCertainty, toolcontract.EffectAttempted)
		}
	})

	t.Run("failed command that staged files reports attempted", func(t *testing.T) {
		t.Parallel()
		h := setupPendingMerge(t)
		h.write("staged.txt", "ready to stage\n")
		lockPath := filepath.Join(h.root, ".git", "refs", "heads", "main.lock")
		res, err := git.NewManager().Operate(t.Context(), h.root, git.OperationRequest{
			Kind:   "merge",
			Action: "continue",
			Paths:  []string{"staged.txt"},
			Review: func(context.Context, []git.RestoreFile) error {
				return os.WriteFile(lockPath, nil, 0o600)
			},
		})
		_ = os.Remove(lockPath)
		testutil.FailErr(t, "operate merge continue with staged path", err)
		if !res.Attempted || !res.AfterObserved || res.Status != git.OperationFailed {
			t.Fatalf("unexpected result: attempted=%v afterObserved=%v status=%q diag=%q", res.Attempted, res.AfterObserved, res.Status, res.Diagnostics)
		}
		if res.Before.Index == res.After.Index {
			t.Fatalf("expected staging to change index digest, before=%q after=%q", res.Before.Index, res.After.Index)
		}
		if res.Before.Head != res.After.Head {
			t.Fatalf("refused commit moved HEAD: before=%q after=%q", res.Before.Head, res.After.Head)
		}
		var stdout, stderr bytes.Buffer
		got, settleErr := settleOperate(t.Context(), prep, res, &meteredOutput{w: &stdout}, &stderr, false, nil)
		testutil.FailErr(t, "settleOperate", settleErr)
		if got.EffectCertainty != toolcontract.EffectAttempted {
			t.Fatalf("EffectCertainty = %q, want %q", got.EffectCertainty, toolcontract.EffectAttempted)
		}
	})
}
