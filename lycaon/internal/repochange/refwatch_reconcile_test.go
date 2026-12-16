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
)

// gitWatchFixture is a repository root watched through a scripted platform stream.
type gitWatchFixture struct {
	root, gitDir, branch string
	platform             *errorTestWatcher
	watcher              *worktreeWatcher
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
	f.platform = &errorTestWatcher{events: make(chan fsnotify.Event), errors: make(chan error), resync: make(chan struct{})}
	f.watcher = &worktreeWatcher{root: root, watcher: f.platform, done: make(chan struct{}), watched: map[string]int{root: 1},
		recursive: true, refs: refObserver{root: root, physicalRoot: root}, scope: sourcescope.New(root, sourcescope.Options{})}
	f.watcher.refs.arm(f.watcher.addMeasuredDir)
	finished := make(chan struct{})
	go func() { f.watcher.loop(t.Context()); close(finished) }()
	t.Cleanup(func() { close(f.watcher.done); <-finished })
	return f
}

// settle returns once the loop has handled every delivery sent before it, since
// the loop takes one delivery at a time.
func (f *gitWatchFixture) settle() {
	f.platform.events <- fsnotify.Event{}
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
		f.platform.events <- fsnotify.Event{Name: path, Op: fsnotify.Write}
	}
	f.settle()
	testutil.Receive(t, "the index change invalidates status", indexed)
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
		{"resync", func() { f.platform.resync <- struct{}{} }},
		{"overflow", func() { f.platform.errors <- fsnotify.ErrEventOverflow }},
		{"stream error", func() { f.platform.errors <- errors.New("stream failed") }},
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
		{"packed-refs", HeadMoved},
		{"refs/heads/main", HeadMoved},
		{"refs/heads/topic", HeadMoved},
		{"logs/HEAD", HeadMoved},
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
		if ev.ProjectDir == f.root && (ev.Kind == HeadMoved || ev.Kind == IndexChanged) {
			got = append(got, ev.Kind)
		}
	}))
	path := filepath.Join(f.gitDir, name)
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
		switch {
		case next == "":
			op = fsnotify.Remove
			testutil.FailErr(t, "remove ref", os.Remove(path))
		default:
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
		event := fsnotify.Event{Name: path, Op: op}
		switch delivery {
		case "event":
			f.platform.events <- event
		case "resync":
			f.platform.resync <- struct{}{}
		case "overflow":
			f.platform.errors <- fsnotify.ErrEventOverflow
		case "error":
			f.platform.errors <- errors.New("stream failed")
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
				f.platform.events <- event
			}
		}
	}
}
