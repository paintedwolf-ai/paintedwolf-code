package git_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
)

type countingLoader struct {
	inner   *git.Manager
	statusN atomic.Int32
	logN    atomic.Int32
}

func (c *countingLoader) Status(ctx context.Context, projectDir string) (*git.GitStatus, error) {
	c.statusN.Add(1)
	return c.inner.Status(ctx, projectDir)
}

func (c *countingLoader) Log(ctx context.Context, projectDir string, opts git.GitLogOpts) ([]git.GitCommit, error) {
	c.logN.Add(1)
	return c.inner.Log(ctx, projectDir, opts)
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	return git.CloneFixtureRepo(t, "worktree-base", func(dir string) {
		mgr := git.NewManager()
		testutil.FailErr(t, "init", mgr.Init(context.Background(), dir))
		path := filepath.Join(dir, "a.txt")
		testutil.FailErr(t, "write", writeFile(path, "one\n"))
		_, commitErr1 := mgr.Commit(context.Background(), dir, git.GitCommitOpts{Message: "init", Paths: []string{"a.txt"}})
		testutil.FailErr(t, "commit", commitErr1)
	})
}

// initControlledNotifyRepo creates a fixture repo whose OS watcher is
// suppressed via ObservedOnDemand so cache invalidation tests receive only
// their own controlled repochange.Notify events, never delayed setup events
// from fixture cloning.
func initControlledNotifyRepo(t *testing.T) string {
	t.Helper()
	dir := initTestRepo(t)
	t.Setenv(configdir.EnvConfigDir, dir)
	if !sourcescope.ObservedOnDemand(dir) {
		t.Fatalf("fixture repo %q was not isolated as on-demand", dir)
	}
	if got := repochangetest.SettleRootStatus(t, dir); got != repochange.SettleUnwatched {
		t.Fatalf("SettleRootStatus(%q) = %v, want SettleUnwatched", dir, got)
	}
	return dir
}

func writeFile(path, body string) error {
	return os.WriteFile(path, []byte(body), 0o644)
}

func TestStatusCache_hitSkipsExec(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	loader := &countingLoader{inner: git.NewManager()}
	cache := git.NewStatusCache(loader)

	_, err := cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "first load", err)
	_, err = cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "second load", err)
	if loader.statusN.Load() != 1 {
		t.Fatalf("status execs = %d want 1", loader.statusN.Load())
	}
}

func TestStatusCache_forceAlwaysExecs(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	loader := &countingLoader{inner: git.NewManager()}
	cache := git.NewStatusCache(loader)

	_, err := cache.GetOrLoad(context.Background(), dir, true)
	testutil.FailErr(t, "force1", err)
	_, err = cache.GetOrLoad(context.Background(), dir, true)
	testutil.FailErr(t, "force2", err)
	if loader.statusN.Load() != 2 {
		t.Fatalf("status execs = %d want 2", loader.statusN.Load())
	}
}

func TestStatusCache_NotifyInvalidates(t *testing.T) {
	dir := initControlledNotifyRepo(t)
	loader := &countingLoader{inner: git.NewManager()}
	cache := git.NewStatusCache(loader)
	t.Cleanup(cache.RegisterRepochangeObserver())

	_, err := cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "load", err)
	repochange.Notify(context.Background(), repochange.Event{ProjectDir: dir, Kind: repochange.HeadMoved})
	_, err = cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "reload", err)
	if loader.statusN.Load() != 2 {
		t.Fatalf("status execs = %d want 2 after invalidate", loader.statusN.Load())
	}
}

func TestStatusCache_WorktreeChangedInvalidates(t *testing.T) {
	dir := initControlledNotifyRepo(t)
	loader := &countingLoader{inner: git.NewManager()}
	cache := git.NewStatusCache(loader)
	t.Cleanup(cache.RegisterRepochangeObserver())

	_, err := cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "load", err)
	// The load's own index refresh reaches the watcher later and would
	// supersede the reload below.
	repochange.Notify(context.Background(), repochange.Event{
		ProjectDir: dir,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"a.txt"},
		Source:     repochange.SourceMutation,
	})
	if !slices.Equal(cache.LastChangeSignal(dir), []repochange.Source{repochange.SourceMutation}) {
		t.Fatalf("LastChangeSignal=%q", cache.LastChangeSignal(dir))
	}
	miss, err := cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "reload after WorktreeChanged", err)
	if loader.statusN.Load() != 2 {
		t.Fatalf("status execs = %d want 2 after WorktreeChanged", loader.statusN.Load())
	}
	if miss.CacheHit {
		t.Fatal("expected miss after WorktreeChanged")
	}
	if !slices.Equal(miss.ChangeSignal, []repochange.Source{repochange.SourceMutation}) {
		t.Fatalf("ChangeSignal=%q", miss.ChangeSignal)
	}
}

func TestStatusCache_singleflightConcurrent(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	loader := &countingLoader{inner: git.NewManager()}
	cache := git.NewStatusCache(loader)

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := cache.GetOrLoad(context.Background(), dir, false)
			if err != nil {
				t.Errorf("GetOrLoad: %v", err)
			}
		}()
	}
	wg.Wait()
	if loader.statusN.Load() != 1 {
		t.Fatalf("concurrent status execs = %d want 1", loader.statusN.Load())
	}
}

func TestStatusCache_ttlExpiryReloads(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	loader := &countingLoader{inner: git.NewManager()}
	clock := time.Now()
	cache := git.NewStatusCache(loader, git.WithStatusCacheClock(func() time.Time { return clock }))

	_, err := cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "load", err)
	clock = clock.Add(git.DefaultStatusCacheTTL + time.Millisecond)
	_, err = cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "after ttl", err)
	if loader.statusN.Load() != 2 {
		t.Fatalf("status execs = %d want 2 after TTL", loader.statusN.Load())
	}
}

func TestStatusCache_RecentSubjectsSeparate(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	loader := &countingLoader{inner: git.NewManager()}
	cache := git.NewStatusCache(loader)

	_, err := cache.GetOrLoad(context.Background(), dir, false)
	testutil.FailErr(t, "status", err)
	if loader.logN.Load() != 0 {
		t.Fatalf("Status hot path must not Log; logN=%d", loader.logN.Load())
	}
	subjects, err := cache.RecentSubjects(context.Background(), dir, false, 5)
	testutil.FailErr(t, "subjects", err)
	if len(subjects) == 0 {
		t.Fatal("expected at least one subject")
	}
	if loader.logN.Load() != 1 {
		t.Fatalf("logN=%d want 1", loader.logN.Load())
	}
}

func TestManager_CommitNotifiesHeadMoved(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	var got repochange.Kind
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == absOr(dir) {
			got = ev.Kind
		}
	}))
	mgr := git.NewManager()
	path := filepath.Join(dir, "b.txt")
	testutil.FailErr(t, "write", writeFile(path, "two\n"))
	_, commitErr2 := mgr.Commit(context.Background(), dir, git.GitCommitOpts{Message: "two", Paths: []string{"b.txt"}})
	testutil.FailErr(t, "commit", commitErr2)
	if got != repochange.HeadMoved {
		t.Fatalf("kind = %v want HeadMoved", got)
	}
}

func TestManager_RestoreNotifiesWorktreeChanged(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	var got repochange.Kind
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if filepath.Clean(ev.ProjectDir) == absOr(dir) {
			got = ev.Kind
		}
	}))
	mgr := git.NewManager()
	path := filepath.Join(dir, "a.txt")
	testutil.FailErr(t, "dirty", writeFile(path, "dirty\n"))
	testutil.FailErr(t, "restore", mgr.Restore(context.Background(), dir, git.GitRestoreOpts{
		Paths: []string{"a.txt"}, Source: "HEAD", Staged: true, Worktree: true,
	}))
	if got != repochange.WorktreeChanged {
		t.Fatalf("kind = %v want WorktreeChanged", got)
	}
}

func TestManager_DiscardAllNotifiesWorktreeChanged(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	var got repochange.Kind
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == absOr(dir) {
			got = ev.Kind
		}
	}))
	mgr := git.NewManager()
	testutil.FailErr(t, "dirty", writeFile(filepath.Join(dir, "a.txt"), "dirty\n"))
	testutil.FailErr(t, "discard", mgr.DiscardAll(context.Background(), dir))
	if got != repochange.WorktreeChanged {
		t.Fatalf("kind = %v want WorktreeChanged", got)
	}
}

func TestManager_StashNotifiesWorktreeChanged(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	var got repochange.Kind
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == absOr(dir) {
			got = ev.Kind
		}
	}))
	mgr := git.NewManager()
	testutil.FailErr(t, "dirty", writeFile(filepath.Join(dir, "a.txt"), "dirty\n"))
	testutil.FailErr(t, "stash", mgr.Stash(context.Background(), dir, "tmp"))
	if got != repochange.WorktreeChanged {
		t.Fatalf("kind = %v want WorktreeChanged", got)
	}
}

func TestManager_CheckoutNotifiesHeadMoved(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	mgr := git.NewManager()
	// Create a second branch with raw git (Manager.Checkout only switches).
	cmd := exec.CommandContext(context.Background(), "git", "-C", dir, "branch", "topic")
	cmd.Env = lyexec.InheritedEnviron()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git branch topic: %v %s", err, out)
	}

	var got repochange.Kind
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.ProjectDir == absOr(dir) {
			got = ev.Kind
		}
	}))
	testutil.FailErr(t, "checkout", mgr.Checkout(context.Background(), dir, "topic"))
	if got != repochange.HeadMoved {
		t.Fatalf("kind = %v want HeadMoved", got)
	}
}

func absOr(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return dir
	}
	return abs
}

// gatedLoader blocks inside Status until the test releases it, so a revalidate
// can be observed while it is still running.
type gatedLoader struct {
	inner   *git.Manager
	statusN atomic.Int32
	entered chan struct{}
	release chan struct{}
}

// coldGatedLoader holds each load until release and reports how the first one ends.
type coldGatedLoader struct {
	inner   *git.Manager
	entered chan struct{}
	release chan struct{}
	loaded  chan error
}

type invalidationGatedLoader struct {
	calls   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (g *invalidationGatedLoader) Status(ctx context.Context, _ string) (*git.GitStatus, error) {
	switch g.calls.Add(1) {
	case 1:
		return &git.GitStatus{}, nil
	case 2:
		close(g.entered)
		select {
		case <-g.release:
			return &git.GitStatus{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	default:
		return &git.GitStatus{Dirty: true}, nil
	}
}

func (g *invalidationGatedLoader) Log(context.Context, string, git.GitLogOpts) ([]git.GitCommit, error) {
	return nil, nil
}

func (g *coldGatedLoader) Status(ctx context.Context, projectDir string) (*git.GitStatus, error) {
	// Later loads find both channels full; only the first is awaited.
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	status, err := g.inner.Status(ctx, projectDir)
	select {
	case g.loaded <- err:
	default:
	}
	return status, err
}

func (g *coldGatedLoader) Log(ctx context.Context, projectDir string, opts git.GitLogOpts) ([]git.GitCommit, error) {
	return g.inner.Log(ctx, projectDir, opts)
}

func (g *gatedLoader) Status(ctx context.Context, projectDir string) (*git.GitStatus, error) {
	if n := g.statusN.Add(1); n > 1 {
		select {
		case g.entered <- struct{}{}:
		default:
		}
		<-g.release
	}
	return g.inner.Status(ctx, projectDir)
}

func (g *gatedLoader) Log(ctx context.Context, projectDir string, opts git.GitLogOpts) ([]git.GitCommit, error) {
	return g.inner.Log(ctx, projectDir, opts)
}

func TestStatusCache_RevalidateServesStaleWhileReloading(t *testing.T) {
	dir := initControlledNotifyRepo(t)
	loader := &gatedLoader{
		inner:   git.NewManager(),
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
	}
	cache := git.NewStatusCache(loader)
	t.Cleanup(cache.RegisterRepochangeObserver())

	first, err := cache.GetOrRevalidate(t.Context(), dir)
	testutil.FailErr(t, "first load", err)
	if first.Status.Dirty {
		t.Fatal("fresh repo reported dirty")
	}

	testutil.FailErr(t, "dirty the tree", writeFile(filepath.Join(dir, "b.txt"), "two\n"))
	repochange.Notify(t.Context(), repochange.Event{ProjectDir: dir, Kind: repochange.WorktreeChanged})

	// The reload is gated, so this call can only return by serving the stale value.
	stale, err := cache.GetOrRevalidate(t.Context(), dir)
	testutil.FailErr(t, "revalidate", err)
	if stale.CacheHit {
		t.Fatal("superseded entry reported as a cache hit")
	}
	if stale.Status.Dirty {
		t.Fatal("revalidate waited for the reload instead of serving the last value")
	}

	select {
	case <-loader.entered:
	case <-t.Context().Done():
		t.Fatal("background revalidate never started")
	}
	close(loader.release)

	for {
		got, err := cache.GetOrRevalidate(t.Context(), dir)
		testutil.FailErr(t, "post-reload read", err)
		if got.Status.Dirty {
			break
		}
		if t.Context().Err() != nil {
			t.Fatal("background revalidate never landed the new status")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStatusCache_RevalidateColdLoadsInline(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	loader := &countingLoader{inner: git.NewManager()}
	cache := git.NewStatusCache(loader)

	got, err := cache.GetOrRevalidate(t.Context(), dir)
	testutil.FailErr(t, "cold revalidate", err)
	if got.Status == nil {
		t.Fatal("cold revalidate returned no status")
	}
	if loader.statusN.Load() != 1 {
		t.Fatalf("status execs = %d want 1", loader.statusN.Load())
	}
}

func TestStatusCache_InvalidationDuringLoadRetriesBeforePublishingFresh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	loader := &invalidationGatedLoader{entered: make(chan struct{}), release: make(chan struct{})}
	cache := git.NewStatusCache(loader)

	_, err := cache.GetOrLoad(t.Context(), dir, false)
	testutil.FailErr(t, "prime cache", err)
	cache.InvalidateWithSource(dir, repochange.SourceMutation)

	done := make(chan git.CachedStatus, 1)
	errs := make(chan error, 1)
	go func() {
		got, loadErr := cache.GetOrLoad(t.Context(), dir, false)
		done <- got
		errs <- loadErr
	}()
	select {
	case <-loader.entered:
	case <-t.Context().Done():
		t.Fatal("reload never started")
	}
	cache.InvalidateWithSource(dir, repochange.SourceWatcher)
	close(loader.release)

	select {
	case err := <-errs:
		testutil.FailErr(t, "reload after invalidation", err)
	case <-t.Context().Done():
		t.Fatal("reload did not finish")
	}
	got := <-done
	if got.Status == nil || !got.Status.Dirty {
		t.Fatalf("status = %+v want retried dirty snapshot", got.Status)
	}
	if calls := loader.calls.Load(); calls != 3 {
		t.Fatalf("status loads = %d want 3", calls)
	}
}

func TestStatusCache_PeekOrRevalidateColdWarmsInBackground(t *testing.T) {
	t.Parallel()
	dir := initTestRepo(t)
	loader := &coldGatedLoader{
		inner:   git.NewManager(),
		entered: make(chan struct{}, 1),
		release: make(chan struct{}),
		loaded:  make(chan error, 1),
	}
	cache := git.NewStatusCache(loader)

	cached, found, err := cache.PeekOrRevalidate(t.Context(), dir)
	testutil.FailErr(t, "peek cold status", err)
	if found || cached.Status != nil {
		t.Fatalf("cold peek = %#v, found = %t", cached, found)
	}
	testutil.Receive(t, "the cold peek starts a background load", loader.entered)
	close(loader.release)

	// The cache drops a background load's error, so the loader is where a failed load shows.
	testutil.FailErr(t, "background status load", testutil.Receive(t, "the background load ends", loader.loaded))
	testutil.WaitFor(t, "the loaded status is cached", func() bool {
		cached, found, err = cache.PeekOrRevalidate(t.Context(), dir)
		testutil.FailErr(t, "peek warmed status", err)
		return found && cached.Status != nil
	})
}

type flushOnFirstStatusLoader struct {
	inner   *git.Manager
	statusN atomic.Int32
}

func (f *flushOnFirstStatusLoader) Status(ctx context.Context, projectDir string) (*git.GitStatus, error) {
	if f.statusN.Add(1) == 1 {
		// Deterministically flush any duplicate watcher initial resync queued by
		// StatusCache.GetOrLoad before the first Status call returns.
		repochange.UseDebounce(ctx, repochange.DefaultDebounce)()
	}
	return f.inner.Status(ctx, projectDir)
}

func (f *flushOnFirstStatusLoader) Log(ctx context.Context, projectDir string, opts git.GitLogOpts) ([]git.GitCommit, error) {
	return f.inner.Log(ctx, projectDir, opts)
}

type lateWatcherEventLoader struct {
	inner   *git.Manager
	linkDir string
	statusN atomic.Int32
}

func (l *lateWatcherEventLoader) Status(ctx context.Context, projectDir string) (*git.GitStatus, error) {
	if l.statusN.Add(1) == 1 {
		// Deliver a late watcher invalidation while the first Status load is in
		// flight (between generation capture and publication).
		repochange.Notify(ctx, repochange.Event{
			ProjectDir: l.linkDir,
			Kind:       repochange.WorktreeChanged,
			Paths:      []string{"a.txt"},
			Source:     repochange.SourceWatcher,
		})
	}
	return l.inner.Status(ctx, projectDir)
}

func (l *lateWatcherEventLoader) Log(ctx context.Context, projectDir string, opts git.GitLogOpts) ([]git.GitCommit, error) {
	return l.inner.Log(ctx, projectDir, opts)
}

func isRootWatcherResync(ev repochange.Event) bool {
	if ev.Kind != repochange.WorktreeChanged {
		return false
	}
	for _, ch := range ev.Changes {
		if ch.Source == repochange.SourceWatcher && ch.Path == "." && ch.Kind == repochange.WorktreeChangeResync {
			return true
		}
	}
	return false
}

func TestStatusCache_SymlinkedRootDoesNotStartDuplicateWatcher(t *testing.T) {
	realDir := initTestRepo(t)
	linkDir := filepath.Join(t.TempDir(), "repo-link")
	testutil.FailErr(t, "symlink repo", os.Symlink(realDir, linkDir))

	wantLink := absOr(linkDir)
	wantReal, err := filepath.EvalSymlinks(realDir)
	testutil.FailErr(t, "eval symlinks realDir", err)
	wantReal = absOr(wantReal)
	matchesRepo := func(dir string) bool {
		return dir == wantLink || dir == wantReal || dir == absOr(realDir)
	}

	resyncs := make(chan string, 4)
	var resyncCount atomic.Int32
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if !isRootWatcherResync(ev) {
			return
		}
		if matchesRepo(ev.ProjectDir) {
			resyncCount.Add(1)
			select {
			case resyncs <- ev.ProjectDir:
			default:
			}
		}
	}))

	repochange.EnsureRoot(t.Context(), linkDir)
	t.Cleanup(func() { repochange.CloseRoot(linkDir) })
	// Drain the single initial watcher root resync deterministically.
	repochange.UseDebounce(t.Context(), repochange.DefaultDebounce)()
	testutil.Receive(t, "initial watcher resync for symlinked root", resyncs)

	fixedNow := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	loader := &flushOnFirstStatusLoader{inner: git.NewManager()}
	cache := git.NewStatusCache(loader, git.WithStatusCacheClock(func() time.Time { return fixedNow }))
	// Forward only deterministic watcher root resyncs and explicit non-watcher
	// events so delayed OS setup echoes (for example macOS FSEvents from
	// initTestRepo) cannot race with the duplicate-watcher invariant, while a
	// second watcher's initial resync still supersedes the first load.
	t.Cleanup(repochange.RegisterObserver(func(_ context.Context, ev repochange.Event) {
		if ev.Kind != repochange.HeadMoved && ev.Kind != repochange.WorktreeChanged && ev.Kind != repochange.IndexChanged {
			return
		}
		if !matchesRepo(ev.ProjectDir) {
			return
		}
		if slices.Equal(ev.Sources(), []repochange.Source{repochange.SourceWatcher}) && !isRootWatcherResync(ev) {
			return
		}
		cache.InvalidateWithSource(ev.ProjectDir, ev.Sources()...)
	}))

	_, err = cache.GetOrLoad(t.Context(), linkDir, false)
	testutil.FailErr(t, "first load through symlinked root", err)
	if !repochange.Coverage(realDir).Watching || !repochange.Coverage(linkDir).Watching {
		t.Errorf("expected active coverage for both spellings: real=%+v link=%+v",
			repochange.Coverage(realDir), repochange.Coverage(linkDir))
	}

	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: linkDir,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"a.txt"},
		Source:     repochange.SourceMutation,
	})
	miss, err := cache.GetOrLoad(t.Context(), linkDir, false)
	testutil.FailErr(t, "reload after WorktreeChanged", err)
	if got := resyncCount.Load(); got != 1 {
		t.Errorf("watcher initial resyncs = %d, want 1 across symlink alias", got)
	}
	if got := loader.statusN.Load(); got != 2 {
		t.Errorf("status execs = %d, want 2 after WorktreeChanged", got)
	}
	if miss.CacheHit || !slices.Equal(miss.ChangeSignal, []repochange.Source{repochange.SourceMutation}) {
		t.Errorf("miss = %+v, want cache miss with SourceMutation", miss)
	}
}

func TestStatusCache_ObserverInvalidatesOnLateWatcherEventDuringLoad(t *testing.T) {
	facts := rootfacts.Install(t)
	realDir := filepath.Join(facts.InsideState, "repo")
	testutil.FailErr(t, "mkdir repo", os.MkdirAll(realDir, 0o700))
	mgr := git.NewManager()
	testutil.FailErr(t, "init", mgr.Init(t.Context(), realDir))
	testutil.FailErr(t, "write", writeFile(filepath.Join(realDir, "a.txt"), "one\n"))
	_, err := mgr.Commit(t.Context(), realDir, git.GitCommitOpts{Message: "init", Paths: []string{"a.txt"}})
	testutil.FailErr(t, "commit", err)
	if !sourcescope.ObservedOnDemand(realDir) {
		t.Fatalf("expected %q to be observed on demand so no background OS watcher runs", realDir)
	}

	linkDir := filepath.Join(t.TempDir(), "repo-link")
	testutil.FailErr(t, "symlink repo", os.Symlink(realDir, linkDir))

	fixedNow := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	loader := &lateWatcherEventLoader{inner: mgr, linkDir: linkDir}
	cache := git.NewStatusCache(loader, git.WithStatusCacheClock(func() time.Time { return fixedNow }))
	t.Cleanup(cache.RegisterRepochangeObserver())

	first, err := cache.GetOrLoad(t.Context(), linkDir, false)
	testutil.FailErr(t, "first load superseded by late watcher event", err)
	if repochange.Coverage(realDir).Watching {
		t.Fatalf("unexpected background watcher on ObservedOnDemand root %q", realDir)
	}
	if got := loader.statusN.Load(); got != 2 {
		t.Fatalf("status execs = %d, want 2 after late watcher invalidation during first load", got)
	}
	if first.CacheHit || !slices.Equal(first.ChangeSignal, []repochange.Source{repochange.SourceWatcher}) {
		t.Fatalf("first = %+v, want cache miss with SourceWatcher", first)
	}

	hit, err := cache.GetOrLoad(t.Context(), linkDir, false)
	testutil.FailErr(t, "cached load after settled retry", err)
	if !hit.CacheHit || loader.statusN.Load() != 2 {
		t.Fatalf("hit = %+v, status execs = %d, want cache hit without third exec", hit, loader.statusN.Load())
	}

	repochange.Notify(t.Context(), repochange.Event{
		ProjectDir: linkDir,
		Kind:       repochange.WorktreeChanged,
		Paths:      []string{"a.txt"},
		Source:     repochange.SourceMutation,
	})
	miss, err := cache.GetOrLoad(t.Context(), linkDir, false)
	testutil.FailErr(t, "reload after WorktreeChanged", err)
	if got := loader.statusN.Load(); got != 3 {
		t.Fatalf("status execs = %d, want 3 after SourceMutation", got)
	}
	if miss.CacheHit || !slices.Equal(miss.ChangeSignal, []repochange.Source{repochange.SourceMutation}) {
		t.Fatalf("miss = %+v, want cache miss with SourceMutation", miss)
	}
}
