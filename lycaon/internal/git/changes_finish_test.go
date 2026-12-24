package git

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

// changeScene is a folder with the repository a change starts from. Linked
// worktrees and new repositories land beside it.
type changeScene struct {
	mgr        *Manager
	root, repo string
}

func newChangeScene(t *testing.T) changeScene {
	t.Helper()
	root := gitrepo.CanonicalDir(CloneFixtureRepo(t, "change-scene", func(root string) {
		repo := filepath.Join(root, "repo")
		testutil.FailErr(t, "create repository folder", os.MkdirAll(repo, 0o755))
		gittest.Run(t, repo, "init", "--initial-branch=main")
		gittest.Run(t, repo, "config", "user.name", "Test")
		gittest.Run(t, repo, "config", "user.email", "test@example.com")
		s := changeScene{root: root, repo: repo}
		s.write(t, "shared.txt", "base\n")
		s.write(t, "kept.txt", "kept\n")
		gittest.CommitAll(t, repo, "Base")
		gittest.Run(t, repo, "checkout", "-b", "feature")
		s.write(t, "feature.txt", "feature\n")
		gittest.CommitAll(t, repo, "Feature")
		gittest.Run(t, repo, "checkout", "-b", "conflicting", "main")
		s.write(t, "shared.txt", "theirs\n")
		gittest.CommitAll(t, repo, "Theirs")
		gittest.Run(t, repo, "checkout", "main")
		s.write(t, "shared.txt", "ours\n")
		gittest.CommitAll(t, repo, "Ours")
	}))
	return changeScene{mgr: NewManager(), root: root, repo: filepath.Join(root, "repo")}
}

func (s changeScene) write(t *testing.T, path, content string) {
	t.Helper()
	testutil.FailErr(t, "write "+path, os.WriteFile(filepath.Join(s.repo, path), []byte(content), 0o644))
}

func (s changeScene) worktree() string { return filepath.Join(s.root, "linked") }

// dirty leaves a staged, an unstaged and an untracked change.
func dirty(t *testing.T, s changeScene) {
	t.Helper()
	s.write(t, "shared.txt", "staged\n")
	gittest.Run(t, s.repo, "add", "--", "shared.txt")
	s.write(t, "kept.txt", "edited\n")
	s.write(t, "new.txt", "new\n")
}

func stashed(t *testing.T, s changeScene) {
	t.Helper()
	dirty(t, s)
	gittest.Run(t, s.repo, "stash", "push", "--include-untracked")
}

func linked(branch string) func(*testing.T, changeScene) {
	return func(t *testing.T, s changeScene) {
		t.Helper()
		gittest.Run(t, s.repo, "worktree", "add", s.worktree(), branch)
	}
}

func removedCheckout(t *testing.T, s changeScene) {
	t.Helper()
	linked("feature")(t, s)
	testutil.FailErr(t, "remove checkout", os.RemoveAll(s.worktree()))
}

func behindUpstream(t *testing.T, s changeScene) {
	t.Helper()
	upstream := filepath.Join(t.TempDir(), "upstream.git")
	gittest.Run(t, s.repo, "clone", "--bare", s.repo, upstream)
	gittest.Run(t, s.repo, "remote", "add", "origin", upstream)
	gittest.Run(t, s.repo, "push", "origin", "--set-upstream", "main")
	gittest.Run(t, s.repo, "reset", "--hard", "HEAD~1")
}

func conflicted(command, ref string) func(*testing.T, changeScene) {
	return func(t *testing.T, s changeScene) {
		t.Helper()
		out, code, err := gitexec.Run(t.Context(), s.repo, []string{command, ref}, hermeticOpts(0))
		if err != nil || code == 0 {
			t.Fatalf("%s %s did not conflict: %v: %s", command, ref, err, out)
		}
	}
}

func bisecting(t *testing.T, s changeScene) {
	t.Helper()
	head, err := ReadHeadSHA(s.repo)
	testutil.FailErr(t, "read HEAD", err)
	testutil.FailErr(t, "start bisect", WriteBisect(t.Context(), s.repo,
		map[string]string{"BISECT_START": "main\n", "BISECT_TERMS": "bad\ngood\n"}, "start\n",
		map[string]string{"refs/bisect/bad": head}))
}

func operate(req OperationRequest) func(context.Context, changeScene) error {
	return func(ctx context.Context, s changeScene) error {
		_, err := s.mgr.Operate(ctx, s.repo, req)
		return err
	}
}

func commit(opts GitCommitOpts) func(context.Context, changeScene) error {
	opts.Message = "Change"
	return func(ctx context.Context, s changeScene) error {
		_, err := s.mgr.Commit(ctx, s.repo, opts)
		return err
	}
}

// repositoryChanges are the operations that change a repository.
var repositoryChanges = []struct {
	name    string
	prepare func(*testing.T, changeScene)
	run     func(context.Context, changeScene) error
}{
	{"commit everything", dirty, commit(GitCommitOpts{})},
	{"commit chosen files", dirty, commit(GitCommitOpts{Paths: []string{"kept.txt", "new.txt"}})},
	{"commit staged work", dirty, commit(GitCommitOpts{StagedOnly: true})},
	{"amend", dirty, commit(GitCommitOpts{Amend: true})},
	{"amend chosen files", dirty, commit(GitCommitOpts{Amend: true, Paths: []string{"kept.txt"}})},

	{"switch branch", nil, func(ctx context.Context, s changeScene) error { return s.mgr.Checkout(ctx, s.repo, "feature") }},
	{"create branch", dirty, func(ctx context.Context, s changeScene) error { return s.mgr.CreateBranch(ctx, s.repo, "topic") }},
	{"stash everything", dirty, func(ctx context.Context, s changeScene) error { return s.mgr.Stash(ctx, s.repo, "Work") }},
	{"discard everything", dirty, func(ctx context.Context, s changeScene) error { return s.mgr.DiscardAll(ctx, s.repo) }},
	{"pull", behindUpstream, func(ctx context.Context, s changeScene) error { return s.mgr.Pull(ctx, s.repo) }},
	{"restore files", dirty, func(ctx context.Context, s changeScene) error {
		return s.mgr.Restore(ctx, s.repo, GitRestoreOpts{Paths: []string{"shared.txt", "kept.txt"}, Source: "HEAD", Staged: true, Worktree: true})
	}},

	{"operation: checkout", nil, operate(OperationRequest{Kind: "checkout", Branch: "feature"})},
	{"operation: checkout new branch", dirty, operate(OperationRequest{Kind: "checkout", Branch: "topic", Create: true})},
	{"operation: checkout detached", nil, operate(OperationRequest{Kind: "checkout", Action: "detach", Ref: "feature"})},
	{"operation: checkout files", dirty, operate(OperationRequest{Kind: "checkout", Action: "paths", Ref: "feature", Paths: []string{"shared.txt"}})},
	{"operation: merge", nil, operate(OperationRequest{Kind: "merge", Ref: "feature"})},
	{"operation: merge with conflicts", nil, operate(OperationRequest{Kind: "merge", Ref: "conflicting"})},
	{"operation: abandon merge", conflicted("merge", "conflicting"), operate(OperationRequest{Kind: "merge", Action: "abort"})},
	{"operation: conclude merge", func(t *testing.T, s changeScene) {
		conflicted("merge", "conflicting")(t, s)
		s.write(t, "shared.txt", "both\n")
	}, operate(OperationRequest{Kind: "merge", Action: "continue", Paths: []string{"shared.txt"}})},
	{"operation: save stash", dirty, operate(OperationRequest{Kind: "stash", Action: "save", Paths: []string{"shared.txt", "kept.txt", "new.txt"}, IncludeUntracked: true})},
	{"operation: apply stash", stashed, operate(OperationRequest{Kind: "stash", Action: "apply", Ref: "stash@{0}", ReinstateIndex: true})},
	{"operation: drop stash", stashed, operate(OperationRequest{Kind: "stash", Action: "drop", Ref: "stash@{0}"})},
	{"operation: add", dirty, operate(OperationRequest{Kind: "add", Paths: []string{"kept.txt", "new.txt"}})},
	{"operation: stage", dirty, operate(OperationRequest{Kind: "stage", Entries: []IndexEntry{
		{Path: "shared.txt", Mode: "100644", Content: []byte("chosen\n")}, {Path: "kept.txt", Remove: true},
	}})},
	{"operation: reset", dirty, operate(OperationRequest{Kind: "reset", Mode: "hard", Ref: "HEAD~1"})},
	{"operation: clean", dirty, operate(OperationRequest{Kind: "clean"})},
	{"operation: cherry-pick", nil, operate(OperationRequest{Kind: "cherry-pick", Ref: "feature"})},
	{"operation: revert", nil, operate(OperationRequest{Kind: "revert", Ref: "HEAD"})},
	{"operation: rebase", nil, operate(OperationRequest{Kind: "rebase", Ref: "feature"})},

	{"land worktree", linked("feature"), land("feature")},
	{"land worktree with conflicts", linked("conflicting"), land("conflicting")},
	{"add worktree", nil, func(ctx context.Context, s changeScene) error {
		return s.mgr.AddWorktree(ctx, s.repo, s.worktree(), "topic", "feature")
	}},
	{"remove worktree", linked("feature"), func(ctx context.Context, s changeScene) error {
		return s.mgr.RemoveWorktree(ctx, s.repo, s.worktree())
	}},
	{"forget missing worktree", removedCheckout, func(ctx context.Context, s changeScene) error {
		return s.mgr.RemoveStaleWorktreeRegistration(ctx, s.repo, s.worktree())
	}},
	{"prune worktrees", removedCheckout, func(ctx context.Context, s changeScene) error { return s.mgr.PruneWorktrees(ctx, s.repo) }},

	{"record bisect", nil, func(ctx context.Context, s changeScene) error {
		head, err := ReadHeadSHA(s.repo)
		if err != nil {
			return err
		}
		return WriteBisect(ctx, s.repo, map[string]string{"BISECT_START": "main\n", "BISECT_TERMS": "bad\ngood\n"}, "start\n",
			map[string]string{"refs/bisect/bad": head, "refs/bisect/good-" + head: head})
	}},
	{"clear bisect", bisecting, func(ctx context.Context, s changeScene) error { return ClearBisect(ctx, s.repo) }},

	{"create repository", nil, func(ctx context.Context, s changeScene) error {
		target := filepath.Join(s.root, "created")
		_, _, err := s.mgr.InitCommand(ctx, s.root, target, nil, nil, io.Discard)
		return err
	}},
	{"clone", nil, func(ctx context.Context, s changeScene) error {
		return s.mgr.Clone(ctx, s.repo, filepath.Join(s.root, "cloned"))
	}},
}

func land(branch string) func(context.Context, changeScene) error {
	return func(ctx context.Context, s changeScene) error {
		_, err := s.mgr.LandWorktree(ctx, WorktreeLandRequest{BaseDir: s.repo, BaseBranch: "main", WorktreePath: s.worktree(), Branch: branch})
		return err
	}
}

// Whenever a request ends, the change it asked for has either not happened or
// happened completely.
func TestAStoppedRequestLeavesNoHalfMadeChange(t *testing.T) {
	t.Parallel()
	for _, change := range repositoryChanges {
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			start := func() changeScene {
				s := newChangeScene(t)
				if change.prepare != nil {
					change.prepare(t, s)
				}
				return s
			}
			s := start()
			before := s.state(t)
			result := change.run(t.Context(), s)
			completed := s.state(t)
			if result == nil && before == completed {
				t.Fatalf("the change had no effect:\n%s", before)
			}
			for at := 1; ; at++ {
				s := start()
				ctx := stopAtChange(t, s.root, at)
				err := change.run(ctx, s)
				got := s.state(t)
				if !ctx.stopped() {
					if got != completed {
						t.Fatalf("an undisturbed request differs (%v):\n%s\nwant\n%s", err, got, completed)
					}
					return
				}
				if got != before && got != completed {
					t.Fatalf("stopped at change %d (%v), the repository is\n%s\nneither unchanged\n%s\nnor complete\n%s", at, err, got, before, completed)
				}
			}
		})
	}
}

// stoppingContext ends when the files under root have changed for the nth time.
// It looks whenever its holder asks about the request, as the start of every
// Git command does.
type stoppingContext struct {
	context.Context
	stop context.CancelFunc
	root string

	mu        sync.Mutex
	seen      string
	remaining int
}

func stopAtChange(t *testing.T, root string, nth int) *stoppingContext {
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(stop)
	return &stoppingContext{Context: ctx, stop: stop, root: root, seen: fileStamps(root), remaining: nth}
}

func (c *stoppingContext) Done() <-chan struct{} {
	c.look()
	return c.Context.Done()
}

func (c *stoppingContext) Err() error {
	c.look()
	return c.Context.Err()
}

func (c *stoppingContext) look() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.remaining == 0 {
		return
	}
	if now := fileStamps(c.root); now != c.seen {
		c.seen = now
		if c.remaining--; c.remaining == 0 {
			c.stop()
		}
	}
}

func (c *stoppingContext) stopped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remaining == 0
}

// fileStamps tells one moment of a folder from another. Git may be writing, so
// a file that vanishes during the walk counts as gone.
func fileStamps(root string) string {
	var out strings.Builder
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // The file is gone.
		}
		if info, err := entry.Info(); err == nil && !entry.IsDir() {
			fmt.Fprintln(&out, path, info.Size(), info.ModTime().UnixNano())
		}
		return nil
	})
	return out.String()
}

// state describes what a person would find in the scene, without times or the
// object IDs that depend on them.
func (s changeScene) state(t *testing.T) string {
	t.Helper()
	var out strings.Builder
	testutil.FailErr(t, "read scene", filepath.WalkDir(s.root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(s.root, path)
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			if entry.IsDir() {
				writeRepositoryState(t, &out, rel, filepath.Dir(path))
				return filepath.SkipDir
			}
			fmt.Fprintln(&out, "linked worktree", rel)
			return nil
		}
		if entry.IsDir() {
			fmt.Fprintln(&out, "folder", rel)
			return nil
		}
		content, err := os.ReadFile(path)
		fmt.Fprintf(&out, "file %s %q\n", rel, content)
		return err
	}))
	return out.String()
}

func writeRepositoryState(t *testing.T, out *strings.Builder, name, dir string) {
	t.Helper()
	fmt.Fprintln(out, "repository", name)
	gitDir := filepath.Join(dir, ".git")
	head, err := os.ReadFile(filepath.Join(gitDir, "HEAD"))
	testutil.FailErr(t, "read HEAD", err)
	if strings.HasPrefix(string(head), "ref:") {
		fmt.Fprint(out, "HEAD ", string(head))
	} else {
		fmt.Fprintln(out, "HEAD detached at", gittest.Run(t, dir, "log", "-1", "--format=%T %s", "HEAD"))
	}
	for _, ref := range splitNonEmptyLines(gittest.Run(t, dir, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/tags")) {
		fmt.Fprintf(out, "%s:\n%s", ref, gittest.Run(t, dir, "log", "--topo-order", "--format=%T %s", ref, "--"))
	}
	for _, ref := range splitNonEmptyLines(gittest.Run(t, dir, "for-each-ref", "--format=%(refname)", "refs/stash")) {
		fmt.Fprintf(out, "%s:\n%s", ref, gittest.Run(t, dir, "log", "--walk-reflogs", "--format=%T", ref, "--"))
	}
	fmt.Fprintf(out, "bisect refs %d\n", len(splitNonEmptyLines(gittest.Run(t, dir, "for-each-ref", "refs/bisect"))))
	fmt.Fprintf(out, "index:\n%s", gittest.Run(t, dir, "ls-files", "--stage"))
	for _, pattern := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-*", "sequencer", "BISECT_*", "worktrees/*", "*.lock"} {
		found, err := filepath.Glob(filepath.Join(gitDir, pattern))
		testutil.FailErr(t, "look for "+pattern, err)
		for _, path := range found {
			fmt.Fprintln(out, "in progress", filepath.Base(path))
		}
	}
}
