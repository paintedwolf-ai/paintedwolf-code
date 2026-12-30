package gitcmd

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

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

	if paths := mergedPaths("/work/repo", []string{"src/a.go", "", " note", "note", "README.md"}); !slices.Equal(paths, []string{
		filepath.Join("/work/repo", "src", "a.go"),
		filepath.Join("/work/repo", " note"),
		filepath.Join("/work/repo", "note"),
		filepath.Join("/work/repo", "README.md"),
	}) {
		t.Fatalf("merged paths = %v", paths)
	}
}

// A Git command reports its repository's object store as what it reads, and
// a mutation that fills the work tree from the store reports those files as
// derived from it; other mutations report none.
func TestGitCommandsReportTheirObjectStore(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve temp root", err)
	for _, dir := range []string{".git/objects", ".git/refs", "sub"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			testutil.FailErr(t, "create object-store dirs", err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		testutil.FailErr(t, "write HEAD", err)
	}
	var flows []evidence.ContentFlow
	ctx := evidence.WithContentFlowObserver(context.Background(), func(f evidence.ContentFlow) { flows = append(flows, f) })
	ctx = reportRepositoryRead(ctx, filepath.Join(root, "sub"))
	store := filepath.Join(root, ".git")
	if len(flows) != 1 || flows[0].Source != store || len(flows[0].Files) != 0 {
		t.Fatalf("read flows = %+v, want the object store", flows)
	}
	merge := Prepared{command: &command{spec: toolcontract.CommandSpecification{Name: "git merge"}}}
	reportObjectFlow(ctx, merge, []string{"src/a.go"})
	if len(flows) != 2 || !slices.Equal(flows[1].Files, []string{filepath.Join(root, "src", "a.go")}) {
		t.Fatalf("merge flows = %+v", flows)
	}
	add := Prepared{command: &command{spec: toolcontract.CommandSpecification{Name: "git add"}}}
	reportObjectFlow(ctx, add, []string{"src/b.go"})
	if len(flows) != 2 {
		t.Fatalf("git add reported derived files: %+v", flows)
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
			name: "failed status with observed index-only change is completed",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Status:        git.OperationFailed,
				ExitCode:      1,
				Before:        git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-before"},
				After:         git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-after"},
			},
			want: toolcontract.EffectCompleted,
		},
		{
			name: "failed status with observed worktree-only change is completed",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Status:        git.OperationFailed,
				ExitCode:      1,
				Before:        git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-same", Dirty: false},
				After:         git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-same", Dirty: true},
			},
			want: toolcontract.EffectCompleted,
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
			name: "error after attempt with observed index-only change is completed",
			res: git.OperationResult{
				Attempted:     true,
				AfterObserved: true,
				Before:        git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-before"},
				After:         git.RepositoryState{Head: "aaa", Branch: "main", Index: "idx-after"},
			},
			err:  errors.New("record Git history failed"),
			want: toolcontract.EffectCompleted,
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

	// 1. Worktree restore reports derived file provenance through InvokeOwner.
	var flows []evidence.ContentFlow
	ctx := evidence.WithContentFlowObserver(t.Context(), func(f evidence.ContentFlow) { flows = append(flows, f) })
	prep := preparePolicyGit(t, h, "git", "restore", "a.txt")
	var stdout, stderr bytes.Buffer
	res, err := prep.InvokeOwner(ctx, h.tc, commandprogram.Streams{Output: &stdout, Error: &stderr})
	testutil.FailErr(t, "worktree restore", err)
	if res.Status != 0 {
		t.Fatalf("worktree restore status = %d, stderr=%q", res.Status, stderr.String())
	}
	wantFile := filepath.Join(h.root, "a.txt")
	if len(flows) != 2 || !slices.Equal(flows[1].Files, []string{wantFile}) {
		t.Fatalf("worktree restore flows = %+v, want derived [%s]", flows, wantFile)
	}

	// 2. Staged-only restore (-S) does not place worktree files, so reports no derived files.
	flows = nil
	ctxStaged := evidence.WithContentFlowObserver(t.Context(), func(f evidence.ContentFlow) { flows = append(flows, f) })
	prepStaged := preparePolicyGit(t, h, "git", "restore", "-S", "staged.txt")
	stdout.Reset()
	stderr.Reset()
	res, err = prepStaged.InvokeOwner(ctxStaged, h.tc, commandprogram.Streams{Output: &stdout, Error: &stderr})
	testutil.FailErr(t, "staged restore", err)
	if res.Status != 0 {
		t.Fatalf("staged restore status = %d, stderr=%q", res.Status, stderr.String())
	}
	if len(flows) != 1 {
		t.Fatalf("staged-only restore unexpectedly reported derived files: %+v", flows)
	}

	// 3. Failed restore reports no derived files.
	flows = nil
	ctxFail := evidence.WithContentFlowObserver(t.Context(), func(f evidence.ContentFlow) { flows = append(flows, f) })
	prepFail := preparePolicyGit(t, h, "git", "restore", "nonexistent.txt")
	stdout.Reset()
	stderr.Reset()
	res, _ = prepFail.InvokeOwner(ctxFail, h.tc, commandprogram.Streams{Output: &stdout, Error: &stderr})
	if res.Status == 0 {
		t.Fatalf("failed restore unexpectedly succeeded")
	}
	if len(flows) != 1 {
		t.Fatalf("failed restore unexpectedly reported derived files: %+v", flows)
	}
}
