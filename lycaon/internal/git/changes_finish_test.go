package git

import (
	"context"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/gitstate"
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
	return changeScene{mgr: NewManagerAt(filepath.Join(t.TempDir(), "locks")), root: root, repo: filepath.Join(root, "repo")}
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

func conflicted(args ...string) func(*testing.T, changeScene) {
	return func(t *testing.T, s changeScene) {
		t.Helper()
		out, code, err := gitexec.Run(t.Context(), s.repo, args, hermeticOpts(0))
		if err != nil || code == 0 {
			t.Fatalf("%v did not conflict: %v: %s", args, err, out)
		}
	}
}

// resolved is conflicted with the conflict settled in the file, not yet staged.
func resolved(args ...string) func(*testing.T, changeScene) {
	return func(t *testing.T, s changeScene) {
		t.Helper()
		conflicted(args...)(t, s)
		s.write(t, "shared.txt", "both\n")
	}
}

func rebasingTwoBranches(t *testing.T, s changeScene) {
	t.Helper()
	gittest.Run(t, s.repo, "branch", "beside")
	resolved("rebase", "--update-refs", "conflicting")(t, s)
}

func bisectingElsewhere(t *testing.T, s changeScene) {
	t.Helper()
	bisecting(t, s)
	gittest.Run(t, s.repo, "checkout", "--detach", "feature")
}

func bisecting(t *testing.T, s changeScene) {
	t.Helper()
	head, err := ReadHeadSHA(s.repo)
	testutil.FailErr(t, "read HEAD", err)
	testutil.FailErr(t, "start bisect", WriteBisect(t.Context(), s.repo,
		map[string]string{"BISECT_START": "main\n", "BISECT_TERMS": "bad\ngood\n"}, "start\n",
		map[string]string{"refs/bisect/bad": head}))
}

// repositoryChange is one way to change a repository.
type repositoryChange struct {
	name    string
	prepare func(*testing.T, changeScene)
	run     func(context.Context, changeScene) error
	// kind and action name the operation, for one that Operate runs.
	kind, action string
	// unchanged marks a request that ends without its change.
	unchanged bool
	// fetches marks a request that brings objects and remote refs before its
	// change begins.
	fetches bool
}

func operation(name string, prepare func(*testing.T, changeScene), req OperationRequest) repositoryChange {
	return repositoryChange{name: "operation: " + name, prepare: prepare, kind: req.Kind, action: req.Action,
		run: func(ctx context.Context, s changeScene) error {
			result, err := s.mgr.Operate(ctx, s.repo, req)
			if err == nil && result.Status == OperationFailed {
				err = fmt.Errorf("operation failed: %s", result.Diagnostics)
			}
			return err
		}}
}

func commit(opts GitCommitOpts) func(context.Context, changeScene) error {
	opts.Message = "Change"
	return func(ctx context.Context, s changeScene) error {
		_, err := s.mgr.Commit(ctx, s.repo, opts)
		return err
	}
}

// repositoryChanges are the operations that change a repository.
var repositoryChanges = []repositoryChange{
	{name: "commit everything", prepare: dirty, run: commit(GitCommitOpts{})},
	{name: "commit chosen files", prepare: dirty, run: commit(GitCommitOpts{Paths: []string{"kept.txt", "new.txt"}})},
	{name: "commit staged work", prepare: dirty, run: commit(GitCommitOpts{StagedOnly: true})},
	{name: "amend", prepare: dirty, run: commit(GitCommitOpts{Amend: true})},
	{name: "settle a commit that was cut off", prepare: cutOffAfterTheCommit, run: func(ctx context.Context, s changeScene) error {
		<-s.mgr.SettleIndexLocks(ctx)
		return nil
	}},
	{name: "amend chosen files", prepare: dirty, run: commit(GitCommitOpts{Amend: true, Paths: []string{"kept.txt"}})},

	{name: "switch branch", run: func(ctx context.Context, s changeScene) error { return s.mgr.Checkout(ctx, s.repo, "feature") }},
	{name: "create branch", prepare: dirty, run: func(ctx context.Context, s changeScene) error { return s.mgr.CreateBranch(ctx, s.repo, "topic") }},
	{name: "stash everything", prepare: dirty, run: func(ctx context.Context, s changeScene) error { return s.mgr.Stash(ctx, s.repo, "Work") }},
	{name: "discard everything", prepare: dirty, run: func(ctx context.Context, s changeScene) error { return s.mgr.DiscardAll(ctx, s.repo) }},
	{name: "pull", prepare: behindUpstream, fetches: true, run: func(ctx context.Context, s changeScene) error { return s.mgr.Pull(ctx, s.repo) }},
	{name: "restore reviewed files", prepare: dirty, run: func(ctx context.Context, s changeScene) error {
		_, err := s.mgr.Restore(ctx, s.repo, GitRestoreOpts{Paths: []string{"shared.txt"}, Source: "HEAD", Staged: true, Worktree: true,
			Review: func(context.Context, []RestoreFile) error { return nil }})
		return err
	}},
	{name: "restore files", prepare: dirty, run: func(ctx context.Context, s changeScene) error {
		_, err := s.mgr.Restore(ctx, s.repo, GitRestoreOpts{Paths: []string{"shared.txt", "kept.txt"}, Source: "HEAD", Staged: true, Worktree: true})
		return err
	}},

	operation("checkout", nil, OperationRequest{Kind: "checkout", Branch: "feature"}),
	operation("checkout new branch", dirty, OperationRequest{Kind: "checkout", Branch: "topic", Create: true}),
	operation("checkout detached", nil, OperationRequest{Kind: "checkout", Action: "detach", Ref: "feature"}),
	operation("checkout the current commit again", dirty, OperationRequest{Kind: "checkout", Action: actionStay, Mode: ModeForce}),
	{name: "checkout files", prepare: dirty, run: func(ctx context.Context, s changeScene) error {
		_, err := s.mgr.Restore(ctx, s.repo, GitRestoreOpts{Paths: []string{"shared.txt"}, Source: "feature", Staged: true, Worktree: true, Checkout: true})
		return err
	}},
	operation("merge", nil, OperationRequest{Kind: "merge", Ref: "feature"}),
	operation("merge with conflicts", nil, OperationRequest{Kind: "merge", Ref: "conflicting"}),
	operation("abandon merge", conflicted("merge", "conflicting"), OperationRequest{Kind: "merge", Action: "abort"}),
	operation("conclude merge", resolved("merge", "conflicting"), OperationRequest{Kind: "merge", Action: "continue", Paths: []string{"shared.txt"}}),
	operation("merge without a commit", nil, OperationRequest{Kind: "merge", Ref: "feature", NoCommit: true, Mode: "no_ff"}),
	operation("save stash", dirty, OperationRequest{Kind: "stash", Action: "save", Paths: []string{"shared.txt", "kept.txt", "new.txt"}, IncludeUntracked: true}),
	operation("apply stash", stashed, OperationRequest{Kind: "stash", Action: "apply", Ref: "stash@{0}", ReinstateIndex: true}),
	operation("pop stash", stashed, OperationRequest{Kind: "stash", Action: "pop", Ref: "stash@{0}", ReinstateIndex: true}),
	operation("drop stash", stashed, OperationRequest{Kind: "stash", Action: "drop", Ref: "stash@{0}"}),
	operation("add", dirty, OperationRequest{Kind: "add", Paths: []string{"kept.txt", "new.txt"}}),
	{name: "operation: stage", prepare: dirty, kind: "stage", run: func(ctx context.Context, s changeScene) error {
		expected, err := ReadStageScope(ctx, s.repo, "shared.txt", "kept.txt")
		if err != nil {
			return err
		}
		_, err = s.mgr.Operate(ctx, s.repo, OperationRequest{Kind: "stage", Entries: []IndexEntry{
			{Path: "shared.txt", Mode: "100644", Content: []byte("chosen\n")}, {Path: "kept.txt", Remove: true},
		}, ExpectedEntries: expected})
		return err
	}},
	operation("reset", dirty, OperationRequest{Kind: "reset", Mode: "hard", Ref: "HEAD~1"}),
	operation("reset files", dirty, OperationRequest{Kind: "reset", Paths: []string{"shared.txt"}}),
	operation("clean", dirty, OperationRequest{Kind: "clean"}),
	operation("cherry-pick", nil, OperationRequest{Kind: "cherry-pick", Ref: "feature"}),
	operation("revert", nil, OperationRequest{Kind: "revert", Ref: "HEAD"}),
	operation("rebase", nil, OperationRequest{Kind: "rebase", Ref: "feature"}),

	operation("continue cherry-pick", resolved("cherry-pick", "conflicting"), OperationRequest{Kind: "cherry-pick", Action: "continue", Paths: []string{"shared.txt"}}),
	operation("skip cherry-pick", conflicted("cherry-pick", "conflicting"), OperationRequest{Kind: "cherry-pick", Action: "skip"}),
	operation("abandon cherry-pick", conflicted("cherry-pick", "conflicting"), OperationRequest{Kind: "cherry-pick", Action: "abort"}),
	operation("continue revert", resolved("revert", "HEAD~1"), OperationRequest{Kind: "revert", Action: "continue", Paths: []string{"shared.txt"}}),
	operation("skip revert", conflicted("revert", "HEAD~1"), OperationRequest{Kind: "revert", Action: "skip"}),
	operation("abandon revert", conflicted("revert", "HEAD~1"), OperationRequest{Kind: "revert", Action: "abort"}),
	operation("continue rebase", resolved("rebase", "conflicting"), OperationRequest{Kind: "rebase", Action: "continue", Paths: []string{"shared.txt"}}),
	operation("continue rebase of two branches", rebasingTwoBranches, OperationRequest{Kind: "rebase", Action: "continue", Paths: []string{"shared.txt"}}),
	operation("skip rebase", conflicted("rebase", "conflicting"), OperationRequest{Kind: "rebase", Action: "skip"}),
	operation("abandon rebase", conflicted("rebase", "conflicting"), OperationRequest{Kind: "rebase", Action: "abort"}),
	operation("end bisect", bisectingElsewhere, OperationRequest{Kind: "checkout", Branch: "main", EndBisect: true}),

	{name: "land worktree", prepare: linked("feature"), run: land("feature")},
	{name: "land worktree with conflicts", prepare: linked("conflicting"), run: land("conflicting"), unchanged: true},
	{name: "add worktree", run: func(ctx context.Context, s changeScene) error {
		return s.mgr.AddWorktree(ctx, s.repo, s.worktree(), "topic", "feature")
	}},
	{name: "remove worktree", prepare: linked("feature"), run: func(ctx context.Context, s changeScene) error {
		return s.mgr.RemoveWorktree(ctx, s.repo, s.worktree())
	}},
	{name: "forget missing worktree", prepare: removedCheckout, run: func(ctx context.Context, s changeScene) error {
		return s.mgr.RemoveStaleWorktreeRegistration(ctx, s.repo, s.worktree())
	}},
	{name: "prune worktrees", prepare: removedCheckout, run: func(ctx context.Context, s changeScene) error { return s.mgr.PruneWorktrees(ctx, s.repo) }},

	{name: "record bisect", run: func(ctx context.Context, s changeScene) error {
		head, err := ReadHeadSHA(s.repo)
		if err != nil {
			return err
		}
		return WriteBisect(ctx, s.repo, map[string]string{"BISECT_START": "main\n", "BISECT_TERMS": "bad\ngood\n"}, "start\n",
			map[string]string{"refs/bisect/bad": head, "refs/bisect/good-" + head: head})
	}},
	{name: "start bisect again", prepare: bisecting, run: func(ctx context.Context, s changeScene) error {
		return StartBisect(ctx, s.repo, map[string]string{"BISECT_START": "feature\n", "BISECT_TERMS": "new\nold\n"}, "again\n", nil)
	}},

	{name: "create repository", run: func(ctx context.Context, s changeScene) error {
		target := filepath.Join(s.root, "created")
		_, _, err := s.mgr.InitCommand(ctx, s.root, target, nil, nil, io.Discard)
		return err
	}},
	{name: "clone", fetches: true, run: func(ctx context.Context, s changeScene) error {
		return s.mgr.Clone(ctx, s.repo, filepath.Join(s.root, "cloned"))
	}},
}

// A commit that fails for any reason leaves the person's selection as it was.
func TestAFailedCommitKeepsTheSelection(t *testing.T) {
	t.Parallel()
	for name, opts := range map[string]GitCommitOpts{
		"everything":   {},
		"chosen files": {Paths: []string{"kept.txt", "new.txt"}},
		"staged work":  {StagedOnly: true},
		"amend":        {Amend: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newChangeScene(t)
			dirty(t, s)
			before := s.state(t)
			testutil.FailErr(t, "block the branch", os.WriteFile(filepath.Join(s.repo, ".git", "refs", "heads", "main.lock"), nil, 0o644))
			if err := commit(opts)(t.Context(), s); err == nil {
				t.Fatal("the commit succeeded with its branch locked")
			}
			testutil.FailErr(t, "free the branch", os.Remove(filepath.Join(s.repo, ".git", "refs", "heads", "main.lock")))
			if got := s.state(t); got != before {
				t.Fatalf("a failed commit left\n%s\nwant\n%s", got, before)
			}
		})
	}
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
	var begun begunChanges
	t.Cleanup(func() {
		// The list above is complete when every function that begins a change, and
		// every action an operation knows, was run by it.
		for _, name := range changingFunctions(t) {
			if !begun.functions[name] {
				t.Errorf("%s changes a repository and no operation here runs it", name)
			}
		}
		for kind, actions := range operationActions {
			for _, action := range actions {
				if !slices.ContainsFunc(repositoryChanges, func(c repositoryChange) bool { return c.kind == kind && c.action == action }) {
					t.Errorf("operation %q with action %q is not run here", kind, action)
				}
			}
		}
	})
	for _, change := range repositoryChanges {
		t.Run(change.name, func(t *testing.T) {
			t.Parallel()
			change.check(t, &begun)
		})
	}
}

func (c repositoryChange) check(t *testing.T, begun *begunChanges) {
	start := func() changeScene {
		s := newChangeScene(t)
		if c.prepare != nil {
			c.prepare(t, s)
		}
		return s
	}
	s := start()
	before := s.state(t)
	untouched := withoutObjects(fileStamps(s.root))
	atBegin := sync.OnceValue(func() string { return withoutObjects(fileStamps(s.root)) })
	result := c.run(begun.watch(t.Context(), func() { atBegin() }), s)
	completed := s.state(t)
	if got := atBegin(); !c.fetches && got != untouched {
		t.Errorf("before the change began the files were\n%s\nwant\n%s", got, untouched)
	}
	if changed := before != completed; changed == c.unchanged {
		t.Fatalf("changed the repository: %v (%v)\n%s", changed, result, completed)
	}
	for at := 1; ; at++ {
		s := start()
		ctx := stopAtChange(t, s.root, at)
		err := c.run(ctx, s)
		got := s.state(t)
		if !ctx.stopped() {
			if got != completed {
				t.Fatalf("an undisturbed request differs (%v):\n%s\nwant\n%s", err, got, completed)
			}
			break
		}
		if got != before && got != completed {
			t.Fatalf("stopped at change %d (%v), the repository is\n%s\nneither unchanged\n%s\nnor complete\n%s", at, err, got, before, completed)
		}
	}
}

// begunChanges are the functions that began a change.
type begunChanges struct {
	mu        sync.Mutex
	functions map[string]bool
}

func (b *begunChanges) watch(ctx context.Context, begins func()) context.Context {
	return gitstate.WithMutationObserver(ctx, func(context.Context, string, gitstate.MutationPaths) (func(context.Context) error, error) {
		begins()
		callers := make([]uintptr, 16)
		frames := runtime.CallersFrames(callers[:runtime.Callers(1, callers)])
		b.mu.Lock()
		defer b.mu.Unlock()
		for more := true; more; {
			var frame runtime.Frame
			frame, more = frames.Next()
			if _, name, ok := strings.Cut(frame.Function, "internal/git."); ok {
				if b.functions == nil {
					b.functions = map[string]bool{}
				}
				b.functions[strings.NewReplacer("(*", "", ")", "").Replace(name)] = true
			}
		}
		return func(context.Context) error { return nil }, nil
	})
}

// changingFunctions are the functions of this package that begin a change.
func changingFunctions(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	testutil.FailErr(t, "list sources", err)
	var names []string
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		testutil.FailErr(t, "parse "+path, err)
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok && sel.Sel.Name == "BeginMutation" {
					names = append(names, functionName(fn))
				}
				return true
			})
		}
	}
	if len(names) == 0 {
		t.Fatal("found no function that begins a change")
	}
	return names
}

func functionName(fn *ast.FuncDecl) string {
	if fn.Recv == nil {
		return fn.Name.Name
	}
	receiver := fn.Recv.List[0].Type
	if star, ok := receiver.(*ast.StarExpr); ok {
		receiver = star.X
	}
	return receiver.(*ast.Ident).Name + "." + fn.Name.Name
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
			return nil
		}
		if info, err := entry.Info(); err == nil && !entry.IsDir() {
			fmt.Fprintln(&out, path, info.Size(), info.ModTime().UnixNano())
		}
		return nil
	})
	return out.String()
}

// withoutObjects leaves out Git's objects. One that nothing names yet harms nobody.
func withoutObjects(stamps string) string {
	var out strings.Builder
	for line := range strings.Lines(stamps) {
		if !strings.Contains(filepath.ToSlash(line), "/objects/") {
			out.WriteString(line)
		}
	}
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
	for _, ref := range strings.Fields(gittest.Run(t, dir, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/tags")) {
		fmt.Fprintf(out, "%s:\n%s", ref, gittest.Run(t, dir, "log", "--topo-order", "--format=%T %s", ref, "--"))
	}
	for _, ref := range strings.Fields(gittest.Run(t, dir, "for-each-ref", "--format=%(refname)", "refs/stash")) {
		fmt.Fprintf(out, "%s:\n%s", ref, gittest.Run(t, dir, "log", "--walk-reflogs", "--format=%T", ref, "--"))
	}
	fmt.Fprintf(out, "bisect refs %d\n", len(strings.Fields(gittest.Run(t, dir, "for-each-ref", "--format=%(refname)", "refs/bisect"))))
	fmt.Fprintf(out, "index:\n%s", gittest.Run(t, dir, "ls-files", "--stage"))
	for _, pattern := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-*", "sequencer", "BISECT_*", "worktrees/*", "*.lock"} {
		found, err := filepath.Glob(filepath.Join(gitDir, pattern))
		testutil.FailErr(t, "look for "+pattern, err)
		for _, path := range found {
			fmt.Fprintln(out, "in progress", filepath.Base(path))
		}
	}
}
