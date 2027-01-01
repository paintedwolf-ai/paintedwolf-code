package repochange

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workscope"
)

// gitWatchFixture is a root and its repository, each watched through a scripted
// platform stream.
type gitWatchFixture struct {
	root, gitDir, branch string
	platform             *errorTestWatcher
	// git is the stream the repository opened last.
	git     *errorTestWatcher
	watcher *worktreeWatcher
}

func newScriptedWatcher() *errorTestWatcher {
	return &errorTestWatcher{events: make(chan fsnotify.Event), errors: make(chan error), resync: make(chan struct{})}
}

func newGitWatchFixture(t *testing.T) *gitWatchFixture {
	t.Helper()
	t.Cleanup(func() { ResetDebouncerForTest(context.Background()) })
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	f := &gitWatchFixture{root: root, gitDir: filepath.Join(root, ".git")}
	f.branch = filepath.Join(f.gitDir, "refs", "heads", "main")
	testutil.FailErr(t, "make refs", os.MkdirAll(filepath.Dir(f.branch), 0o755))
	testutil.FailErr(t, "make logs", os.MkdirAll(filepath.Join(f.gitDir, "logs"), 0o755))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(f.gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	testutil.FailErr(t, "write branch", os.WriteFile(f.branch, []byte(strings.Repeat("a", 40)+"\n"), 0o644))
	f.platform = newScriptedWatcher()
	var work workscope.Group
	repositories := newRepositoryWatches(64, nil, &work)
	repositories.open = func(string) (PlatformWatcher, error) {
		f.git = newScriptedWatcher()
		return f.git, nil
	}
	f.watcher = &worktreeWatcher{root: root, watcher: f.platform, done: make(chan struct{}), watched: map[string]int{root: 1},
		recursive: true, refs: refObserver{root: root, repositories: repositories, work: &work}, scope: sourcescope.New(root, sourcescope.Options{})}
	f.watcher.refs.arm(t.Context())
	finished := make(chan struct{})
	go func() { f.watcher.loop(t.Context(), nil); close(finished) }()
	t.Cleanup(func() { close(f.watcher.done); <-finished; f.watcher.refs.close() })
	return f
}

// settle returns once both loops have handled every delivery sent before it,
// since a loop takes one delivery at a time.
func (f *gitWatchFixture) settle() {
	f.platform.events <- fsnotify.Event{}
	f.git.events <- fsnotify.Event{}
}

func (f *gitWatchFixture) headMoveScheduled() bool {
	f.watcher.refs.mu.Lock()
	defer f.watcher.refs.mu.Unlock()
	return f.watcher.refs.timer != nil
}

// `git add` traffic changes the index, its lock and FETCH_HEAD: status is
// invalidated and no head move is scheduled.
func TestIndexChurnSchedulesNoHeadMove(t *testing.T) {
	f := newGitWatchFixture(t)
	indexed := make(chan struct{}, 4)
	unbind := RegisterObserver(func(_ context.Context, event Event) {
		if event.ProjectDir == f.root && event.Kind == IndexChanged {
			indexed <- struct{}{}
		}
	})
	defer unbind()
	for _, name := range []string{"index.lock", "index", "FETCH_HEAD"} {
		path := filepath.Join(f.gitDir, name)
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte("x"), 0o644))
		f.git.events <- fsnotify.Event{Name: path, Op: fsnotify.Write}
	}
	f.settle()
	if len(indexed) == 0 {
		t.Fatal("the index change was not reported")
	}
	if f.headMoveScheduled() {
		t.Fatal("index churn scheduled HeadMoved")
	}
}

// A head that moves while the stream is dropping events is reported once the
// stream says so, whichever way it says it.
func TestRefsAreReconciledAfterADroppedEventWindow(t *testing.T) {
	f := newGitWatchFixture(t)
	moved := make(chan struct{}, 8)
	unbind := RegisterObserver(func(_ context.Context, event Event) {
		if event.ProjectDir == f.root && event.Kind == HeadMoved {
			moved <- struct{}{}
		}
	})
	defer unbind()

	gaps := []struct {
		name string
		end  func()
	}{
		{"resync", func() { f.git.resync <- struct{}{} }},
		{"overflow", func() { f.git.errors <- fsnotify.ErrEventOverflow }},
		{"stream error", func() { f.git.errors <- errors.New("stream failed") }},
	}
	for i, gap := range gaps {
		// The move's own events are the ones the window dropped.
		testutil.FailErr(t, "move branch", os.WriteFile(f.branch, []byte(strings.Repeat(fmt.Sprint(i), 40)+"\n"), 0o644))
		gap.end()
		f.settle()
		if !f.headMoveScheduled() {
			t.Fatalf("%s: a head moved in the gap and no HeadMoved was scheduled", gap.name)
		}
		testutil.Receive(t, gap.name+": HeadMoved is reported", moved)
	}
}

// The .git entry of a root may be replaced in a window the root's own stream
// dropped. Whichever way the stream says so, the root follows its new repository.
func TestARootLooksForItsRepositoryAfterADroppedEventWindow(t *testing.T) {
	f := newGitWatchFixture(t)
	entry, outside := f.gitDir, t.TempDir()
	for i, gap := range []struct {
		name string
		end  func()
	}{
		{"resync", func() { f.platform.resync <- struct{}{} }},
		{"overflow", func() { f.platform.errors <- fsnotify.ErrEventOverflow }},
		{"stream error", func() { f.platform.errors <- errors.New("stream failed") }},
	} {
		gitDir, err := filepath.EvalSymlinks(outside)
		testutil.FailErr(t, "resolve folder", err)
		gitDir = makeDir(t, filepath.Join(gitDir, fmt.Sprint(i)))
		testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
		testutil.FailErr(t, "remove entry", os.RemoveAll(entry))
		testutil.FailErr(t, "write pointer", os.WriteFile(entry, []byte("gitdir: "+gitDir+"\n"), 0o644))
		gap.end()
		f.settle()
		if !f.watcher.watchesDir(f.root) {
			t.Fatalf("%s: replacing the repository lost worktree coverage", gap.name)
		}
		if got := f.watcher.refs.surfaces.gitDir; got != gitDir || !f.watcher.refs.complete() {
			t.Errorf("%s: the root follows %s, complete %t; want %s", gap.name, got, f.watcher.refs.complete(), gitDir)
		}
	}
}

// Registration is observationally neutral. For each Git surface, inserting
// directory replays between the disk change and its delivery must preserve
// the same notification trace, even if only reconciliation sees the change.
// The oracle uses bytes written by the test, independent of watcher state.
func TestRefWatchRegistrationPreservesTransitions(t *testing.T) {
	for _, surface := range []struct {
		name string
		kind Kind
	}{
		{"index", IndexChanged},
		{"HEAD", HeadMoved},
		{"packed-refs", RefsChanged},
		{"refs/heads/main", HeadMoved},
		{"refs/heads/topic", RefsChanged},
		{"logs/HEAD", HeadMoved},
		{"refs/tags/v1", RefsChanged},
		{"refs/remotes/origin/main", RefsChanged},
	} {
		for _, delivery := range []string{"event", "resync", "overflow", "error"} {
			for _, replays := range []int{0, 1, 3} {
				name := fmt.Sprintf("%s/%s/replays=%d", surface.name, delivery, replays)
				t.Run(name, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						checkRefTrace(t, surface.name, surface.kind, delivery, replays)
					})
				})
			}
		}
	}
}

func checkRefTrace(t *testing.T, name string, kind Kind, delivery string, replays int) {
	t.Helper()
	f := newGitWatchFixture(t)
	var got, want []Kind
	t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
		if ev.ProjectDir == f.root && ev.Kind != WorktreeChanged {
			got = append(got, ev.Kind)
		}
	}))
	path := filepath.Join(f.gitDir, name)
	testutil.FailErr(t, "make ref folder", os.MkdirAll(filepath.Dir(path), 0o755))
	previous, err := os.ReadFile(path)
	if !errors.Is(err, os.ErrNotExist) {
		testutil.FailErr(t, "read starting ref", err)
	}
	a, b := strings.Repeat("b", 40)+"\n", strings.Repeat("c", 40)+"\n"
	contents := []string{a, a, b, a}
	// Removing HEAD invalidates repository discovery itself.
	if name != "HEAD" {
		contents = append(contents, "", a)
	}
	for step, next := range contents {
		op := fsnotify.Write
		if next == "" {
			op = fsnotify.Remove
			testutil.FailErr(t, "remove ref", os.Remove(path))
		} else {
			if len(previous) == 0 {
				op = fsnotify.Create
			}
			testutil.FailErr(t, "write ref", os.WriteFile(path, []byte(next), 0o600))
		}
		if next != string(previous) {
			want = append(want, kind)
		}
		previous = []byte(next)
		for range replays {
			f.platform.events <- fsnotify.Event{Name: f.gitDir, Op: fsnotify.Create}
		}
		// A replay can open another repository stream; wait for it.
		f.platform.events <- fsnotify.Event{}
		event := fsnotify.Event{Name: path, Op: op}
		switch delivery {
		case "event":
			f.git.events <- event
		case "resync":
			f.git.resync <- struct{}{}
		case "overflow":
			f.git.errors <- fsnotify.ErrEventOverflow
		case "error":
			f.git.errors <- errors.New("stream failed")
		}
		for turn := range 2 {
			f.settle()
			time.Sleep(2 * refNotifyDebounce)
			synctest.Wait()
			if !slices.Equal(got, want) {
				t.Fatalf("step %d delivery %d: notifications %v, want %v", step, turn, got, want)
			}
			if turn == 0 {
				// Even a late original event after recovery must be quiet.
				f.git.events <- event
			}
		}
	}
}

// A stream can repeat changes that were made before the watch began. Whatever
// the repository already held then is not a change, in the main checkout and in
// a linked one.
func TestNoticesOlderThanTheWatchReportNoGitChange(t *testing.T) {
	common := filepath.Join(t.TempDir(), "main", ".git")
	common, err := filepath.EvalSymlinks(makeDir(t, common))
	testutil.FailErr(t, "resolve git folder", err)
	linked := filepath.Join(filepath.Dir(filepath.Dir(common)), "side")
	admin := filepath.Join(common, "worktrees", "side")
	for path, content := range map[string]string{
		filepath.Join(common, "HEAD"):                          "ref: refs/heads/main\n",
		filepath.Join(common, "index"):                         "index",
		filepath.Join(common, "packed-refs"):                   "# pack-refs\n",
		filepath.Join(common, "logs", "HEAD"):                  "commit: seed\n",
		filepath.Join(common, "logs", "refs", "heads", "main"): "commit: seed\n",
		filepath.Join(common, "refs", "heads", "main"):         strings.Repeat("a", 40) + "\n",
		filepath.Join(common, "refs", "heads", "feat", "one"):  strings.Repeat("b", 40) + "\n",
		filepath.Join(admin, "HEAD"):                           "ref: refs/heads/feat/one\n",
		filepath.Join(admin, "index"):                          "index",
		filepath.Join(admin, "commondir"):                      "../..\n",
		filepath.Join(admin, "gitdir"):                         filepath.Join(linked, ".git") + "\n",
		filepath.Join(admin, "logs", "HEAD"):                   "checkout: moving\n",
		filepath.Join(linked, ".git"):                          "gitdir: " + admin + "\n",
	} {
		makeDir(t, filepath.Dir(path))
		testutil.FailErr(t, "write "+path, os.WriteFile(path, []byte(content), 0o600))
	}
	for name, root := range map[string]string{"main checkout": filepath.Dir(common), "linked checkout": linked} {
		t.Run(name, func(t *testing.T) {
			var reported []string
			replaying := ""
			t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
				if ev.ProjectDir == root {
					reported = append(reported, replaying)
				}
			}))
			refs := newRepositoryFixture(t).checkout(root)
			if _, ok := refs.repository.files.states[filepath.Join(common, "refs", "heads", "main")]; !ok {
				t.Fatal("the repository's branches are not followed")
			}
			testutil.FailErr(t, "walk git folder", filepath.WalkDir(common, func(path string, _ os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				for _, name := range []string{path, path + ".lock"} {
					replaying = name
					refs.repository.observe(t.Context(), fsnotify.Event{Name: name, Op: fsnotify.Create | fsnotify.Write | fsnotify.Remove})
					if takeChange(refs) != 0 {
						reported = append(reported, name)
					}
				}
				return nil
			}))
			if len(reported) != 0 {
				t.Fatalf("reported as changed: %v", reported)
			}
		})
	}
}

// A linked checkout that is added, switched and removed is reported each time,
// also when only its folder is announced.
func TestLinkedCheckoutChangesAreReported(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	gitDir := filepath.Join(root, ".git")
	admin := filepath.Join(gitDir, "worktrees", "side")
	head := filepath.Join(admin, "HEAD")
	makeDir(t, filepath.Join(gitDir, "refs", "heads"))
	testutil.FailErr(t, "write HEAD", os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600))
	refs := newRepositoryFixture(t).checkout(root)
	for _, step := range []struct {
		name   string
		change func() error
		event  fsnotify.Event
	}{
		{"adding", func() error {
			makeDir(t, admin)
			return os.WriteFile(head, []byte("ref: refs/heads/one\n"), 0o600)
		}, fsnotify.Event{Name: filepath.Dir(admin), Op: fsnotify.Create}},
		{"switching", func() error {
			return os.WriteFile(head, []byte("ref: refs/heads/two\n"), 0o600)
		}, fsnotify.Event{Name: head + ".lock", Op: fsnotify.Rename}},
		{"removing", func() error { return os.RemoveAll(admin) }, fsnotify.Event{Name: admin, Op: fsnotify.Remove}},
	} {
		testutil.FailErr(t, step.name, step.change())
		refs.repository.observe(t.Context(), step.event)
		if takeChange(refs) != HeadMoved {
			t.Errorf("%s the linked checkout was not reported", step.name)
		}
	}
}

// takeChange withdraws the scheduled event and returns its kind, or zero.
func takeChange(refs *refObserver) Kind {
	refs.mu.Lock()
	defer refs.mu.Unlock()
	if refs.timer == nil {
		return 0
	}
	if refs.timer.Stop() {
		refs.finish()
	}
	kind := refs.moving
	refs.timer, refs.finish, refs.moving = nil, nil, 0
	return kind
}

func makeDir(t *testing.T, path string) string {
	t.Helper()
	testutil.FailErr(t, "make "+path, os.MkdirAll(path, 0o700))
	return path
}

// Packed refs hold local branches, tags and remote branches in one file, and a
// checkout's log repeats every remote branch.
func TestChangedRefsAreToldApart(t *testing.T) {
	branch := strings.Repeat("a", 40) + " refs/heads/main\n"
	tag := strings.Repeat("b", 40) + " refs/tags/v1\n^" + strings.Repeat("c", 40) + "\n"
	remote := strings.Repeat("d", 40) + " refs/remotes/origin/main\n"
	for _, step := range []struct {
		name  string
		files map[string]string
		want  []Kind
	}{
		{"packed tag", map[string]string{"packed-refs": "# pack-refs with: peeled\n" + tag}, []Kind{RefsChanged}},
		{"packed remote branch", map[string]string{"packed-refs": remote}, []Kind{RefsChanged}},
		{"packed branch", map[string]string{"packed-refs": branch}, []Kind{RefsChanged}},
		{"log of a remote branch", map[string]string{"logs/refs/remotes/origin/main": "fetch\n"}, nil},
		{"pull", map[string]string{"refs/remotes/origin/main": remote[:41], "refs/heads/main": remote[:41]}, []Kind{HeadMoved}},
	} {
		t.Run(step.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newGitWatchFixture(t)
				var got []Kind
				t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
					if ev.ProjectDir == f.root && ev.Kind != WorktreeChanged {
						got = append(got, ev.Kind)
					}
				}))
				for name, content := range step.files {
					path := filepath.Join(f.gitDir, filepath.FromSlash(name))
					testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Dir(path), 0o755))
					testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(content), 0o600))
					f.git.events <- fsnotify.Event{Name: path, Op: fsnotify.Create}
				}
				f.settle()
				time.Sleep(2 * refNotifyDebounce)
				synctest.Wait()
				if !slices.Equal(got, step.want) {
					t.Fatalf("notifications %v, want %v", got, step.want)
				}
			})
		})
	}
}
