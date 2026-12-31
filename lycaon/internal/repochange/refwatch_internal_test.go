package repochange

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A running timer callback must observe closure.
func TestScheduleHeadNotifyStaysSilentOnceClosed(t *testing.T) {
	root := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		var moved atomic.Int32
		unbind := RegisterObserver(func(_ context.Context, ev Event) {
			if ev.Kind == HeadMoved {
				moved.Add(1)
			}
		})
		defer unbind()
		refs := &refObserver{root: root}

		// Leave the timer running to exercise the callback fence.
		refs.schedule(context.Background(), HeadMoved)
		refs.mu.Lock()
		refs.closed = true
		refs.mu.Unlock()
		time.Sleep(2 * refNotifyDebounce)
		synctest.Wait()
		if moved.Load() != 0 {
			t.Fatalf("closed watcher emitted HeadMoved x%d", moved.Load())
		}

		// A ref event arriving after the close arms nothing at all.
		refs.schedule(context.Background(), HeadMoved)
		refs.mu.Lock()
		armed := refs.timer != nil
		refs.mu.Unlock()
		if armed {
			t.Fatal("closed watcher armed a fresh HeadMoved timer")
		}
	})
}

// The root reaches its repository through a symlink, as macOS temp and home
// paths do. Its events carry the root's own name.
func TestAliasedRootIsToldAboutItsRepository(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newRepositoryFixture(t)
		main, _ := f.repository(t, 1, 0)
		alias := filepath.Join(t.TempDir(), "alias")
		testutil.FailErr(t, "alias root", os.Symlink(main, alias))
		var told atomic.Int32
		t.Cleanup(RegisterObserver(func(_ context.Context, ev Event) {
			if ev.ProjectDir == alias && ev.Kind == HeadMoved {
				told.Add(1)
			}
		}))
		refs := f.checkout(alias)
		branch := filepath.Join(main, ".git", "refs", "heads", "main")
		testutil.FailErr(t, "move branch", os.WriteFile(branch, []byte("moved\n"), 0o600))
		refs.repository.observe(t.Context(), fsnotify.Event{Name: branch, Op: fsnotify.Write})
		time.Sleep(2 * refNotifyDebounce)
		synctest.Wait()
		if told.Load() != 1 {
			t.Fatalf("the aliased root was told %d times", told.Load())
		}
	})
}
