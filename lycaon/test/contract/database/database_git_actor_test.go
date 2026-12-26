package database

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/sourcerelations"
	"github.com/lycaon/lycaon/pkg/api"
)

type writeLegWorkspace struct{}

func (writeLegWorkspace) ValidateMeta(context.Context) error { return nil }

func (writeLegWorkspace) EnsureParents(context.Context, string) error { return nil }

func runGitCommandFixture(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, code, err := gitexec.Run(t.Context(), dir, args, gitexec.Opts{
		Profile: gitexec.ProfileHermetic,
		Identity: &gitexec.Identity{
			Name:      "Fixture Author",
			Email:     "fixture@example.com",
			Timestamp: time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC),
		},
		ExtraConfig: []string{"init.defaultBranch=main"},
	})
	testutil.FailErr(t, "git "+strings.Join(args, " "), err)
	if code != 0 {
		t.Fatalf("git %s exited %d: %s", strings.Join(args, " "), code, string(out))
	}
	return strings.TrimSpace(string(out))
}

// TestGitRelationsDivergentWorkerBranchThroughCommandPath proves through the
// real toolhost sqlite3 command path that:
//  1. A coordinator reads the project's physical HEAD and working tree.
//  2. A worker with a divergent worktree (WorkerBranchRoot) reads its own
//     branch commits and status, never the project's physical HEAD.
//  3. A worker whose authoritative worktree is unavailable returns status 3
//     instead of leaking physical HEAD.
func TestGitRelationsDivergentWorkerBranchThroughCommandPath(t *testing.T) {
	f, _, _, _ := recordsFixture(t, []string{"root"})
	f.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile {
		return []sandbox.ToolProfile{{
			ID:             "fixture",
			Tools:          map[string]bool{"command": true},
			CommandEffects: toolcontract.AllCommandEffects(),
			Records:        []recordrelations.Kind{"session", "root"},
		}}
	})

	// Initialize the fixture's primary root as a real Git repository on main.
	projectDir := f.Dir
	runGitCommandFixture(t, projectDir, "init")
	testutil.FailErr(t, "write base", os.WriteFile(filepath.Join(projectDir, "base.txt"), []byte("base\n"), 0o600))
	runGitCommandFixture(t, projectDir, "add", "base.txt")
	runGitCommandFixture(t, projectDir, "commit", "-m", "base commit")

	// Create a divergent linked worktree for the worker on worker-branch.
	workerDir := filepath.Join(t.TempDir(), "worker-wt")
	runGitCommandFixture(t, projectDir, "worktree", "add", "-b", "worker-branch", workerDir)
	testutil.FailErr(t, "write worker file", os.WriteFile(filepath.Join(workerDir, "worker.txt"), []byte("worker\n"), 0o600))
	runGitCommandFixture(t, workerDir, "add", "worker.txt")
	runGitCommandFixture(t, workerDir, "commit", "-m", "worker divergent commit")
	workerSHA := runGitCommandFixture(t, workerDir, "rev-parse", "HEAD")
	testutil.FailErr(t, "write worker dirty", os.WriteFile(filepath.Join(workerDir, "worker_dirty.txt"), []byte("dirty\n"), 0o600))

	// Advance physical HEAD on main independently.
	testutil.FailErr(t, "write main file", os.WriteFile(filepath.Join(projectDir, "main.txt"), []byte("main\n"), 0o600))
	runGitCommandFixture(t, projectDir, "add", "main.txt")
	runGitCommandFixture(t, projectDir, "commit", "-m", "main divergent commit")
	mainSHA := runGitCommandFixture(t, projectDir, "rev-parse", "HEAD")
	testutil.FailErr(t, "write main dirty", os.WriteFile(filepath.Join(projectDir, "main_dirty.txt"), []byte("dirty\n"), 0o600))

	baseConfigure := f.Configure
	bindGit := func(tc *tools.ToolContext) {
		call := *tc
		tc.Host.RootRecordReaders = func(rootID, _ string) *recordrelations.Readers {
			readers := &recordrelations.Readers{}
			for _, root := range call.Source.Roots {
				if root.ID != rootID {
					continue
				}
				sourcerelations.BindGit(t.Context(), readers, call, root, func(ctx context.Context) (func(string) bool, error) {
					scope, err := f.Boundary.CompileReadScope(ctx, root.Path, call.ProfileID())
					return func(rel string) bool { return scope.Filter(rel, false) }, err
				})
			}
			return readers
		}
	}

	t.Run("coordinator_sees_main", func(t *testing.T) {
		f.Configure = func(tc *tools.ToolContext) {
			baseConfigure(tc)
			bindGit(tc)
		}
		got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" "SELECT c.sha, r.name FROM git_commits c JOIN git_refs r ON c.root_id = r.root_id AND c.sha = r.sha WHERE r.is_head; SELECT path FROM git_status"`)
		if got.Status != 0 {
			t.Fatalf("coordinator query status=%d stderr=%q stdout=%q", got.Status, got.Stderr, got.Stdout)
		}
		wantJoined := mainSHA + "|refs/heads/main"
		if !strings.Contains(got.Stdout, wantJoined) || strings.Contains(got.Stdout, workerSHA) {
			t.Fatalf("coordinator composed join mismatch: got %q, want %q without workerSHA %s", got.Stdout, wantJoined, workerSHA)
		}
		if !strings.Contains(got.Stdout, "main_dirty.txt") || strings.Contains(got.Stdout, "worker_dirty.txt") {
			t.Fatalf("coordinator status mismatch: got %q", got.Stdout)
		}
	})

	t.Run("divergent_worker_sees_worker_worktree_history_and_status", func(t *testing.T) {
		f.Configure = func(tc *tools.ToolContext) {
			baseConfigure(tc)
			tc.Identity.WorkerJobID = "job-w1"
			tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
			tc.Source.WorkerBranchRoot = workerDir
			tc.Source.BranchWorkspace = writeLegWorkspace{}
			bindGit(tc)
		}
		got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" "SELECT sha FROM git_commits; SELECT path FROM git_status"`)
		if got.Status != 0 {
			t.Fatalf("worker query status=%d refusal=%+v stderr=%q stdout=%q", got.Status, got.Refusal, got.Stderr, got.Stdout)
		}
		if !strings.Contains(got.Stdout, workerSHA) || strings.Contains(got.Stdout, mainSHA) {
			t.Fatalf("worker commits mismatch: got %q, want workerSHA %s without mainSHA %s", got.Stdout, workerSHA, mainSHA)
		}
		if !strings.Contains(got.Stdout, "worker_dirty.txt") || strings.Contains(got.Stdout, "main_dirty.txt") {
			t.Fatalf("worker status mismatch: got %q", got.Stdout)
		}
	})

	t.Run("worker_with_unavailable_worktree_marks_incomplete_and_never_leaks_physical_head", func(t *testing.T) {
		f.Configure = func(tc *tools.ToolContext) {
			baseConfigure(tc)
			tc.Identity.WorkerJobID = "job-w2"
			tc.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
			tc.Source.WorkerBranchRoot = ""
			bindGit(tc)
		}
		got := callComposedProgram(t, f, `sqlite3 -readonly "$db/root.db" "SELECT sha FROM git_commits"`)
		if got.Status != 3 {
			t.Fatalf("unavailable worker view status=%d stderr=%q stdout=%q, want status=3", got.Status, got.Stderr, got.Stdout)
		}
		if strings.Contains(got.Stdout, mainSHA) {
			t.Fatalf("unavailable worker view leaked physical HEAD %s: %q", mainSHA, got.Stdout)
		}
	})
}
