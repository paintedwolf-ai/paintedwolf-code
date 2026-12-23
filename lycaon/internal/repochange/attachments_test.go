package repochange

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/descriptors"
	"github.com/lycaon/lycaon/internal/testutil"
)

func newWatcherRegistry() *watcherRegistry {
	return newWatcherRegistryWithAttachments(&attachmentRegistry{})
}

func newLimitedWatcherRegistry(maxDirs, budget int) *watcherRegistry {
	r := newWatcherRegistry()
	r.maxDirs, r.budget = maxDirs, descriptors.NewWatchRegistrations(budget)
	return r
}

func (r *watcherRegistry) SetAttachments(attached Attachments) func() {
	if r == nil {
		return func() {}
	}
	return r.attachments.set(attached)
}

func TestReleasedRootIsWatchedAgainOnlyWhenAttached(t *testing.T) {
	r := newWatcherRegistry()
	t.Cleanup(r.CloseAll)
	resolve := func() string {
		t.Helper()
		dir, err := filepath.EvalSymlinks(t.TempDir())
		testutil.FailErr(t, "resolve root", err)
		return dir
	}
	detached, linked := resolve(), resolve()

	attached := true
	refusing := r.SetAttachments(func(context.Context, string) (bool, error) {
		return false, errors.New("registry closed")
	})
	release := r.SetAttachments(func(_ context.Context, root string) (bool, error) {
		return root == detached && attached, nil
	})

	r.ensure(t.Context(), detached, true)
	if !r.Coverage(detached).Watching {
		t.Fatal("attached root was not watched")
	}
	attached = false
	r.ReleaseRoot(detached)
	r.Ensure(t.Context(), detached)
	if r.Coverage(detached).Watching {
		t.Fatal("caller holding the released root reopened its watch")
	}

	// A linked worktree is never in the project registry; only callers that
	// require an attachment leave it unwatched.
	r.ensure(t.Context(), linked, true)
	if r.Coverage(linked).Watching {
		t.Fatal("attachment-only caller watched an unattached root")
	}
	r.Ensure(t.Context(), linked)
	if !r.Coverage(linked).Watching {
		t.Fatal("root that was never released was refused a watch")
	}

	attached = true
	r.Ensure(t.Context(), detached)
	if !r.Coverage(detached).Watching {
		t.Fatal("reattached root was not watchable again")
	}

	// With no authority registered, a released root opens like any other.
	r.ReleaseRoot(detached)
	release()
	refusing()
	r.Ensure(t.Context(), detached)
	if !r.Coverage(detached).Watching {
		t.Fatal("root was not watched after every authority was released")
	}
}

// A caller that loses the race to open a root waits for the winner's opening,
// so it never reads an epoch from before the watch began.
func TestEnsureWaitsForWatchOpenedDuringItsAttachmentCheck(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	synctest.Test(t, func(t *testing.T) {
		r := newWatcherRegistry()
		opening := &worktreeWatcher{}
		opening.startup.begin()
		release := r.SetAttachments(func(context.Context, string) (bool, error) {
			r.mu.Lock()
			r.byDir[root] = opening
			r.mu.Unlock()
			return true, nil
		})
		defer release()

		returned := make(chan struct{})
		go func() { r.ensure(t.Context(), root, true); close(returned) }()
		synctest.Wait()
		select {
		case <-returned:
			t.Fatal("Ensure returned before the concurrent watch reserved its opening")
		default:
		}
		opening.mu.Lock()
		ready := opening.startup.finishOpening()
		opening.mu.Unlock()
		close(ready)
		<-returned
	})
}

func TestCloseRootRetiresInFlightEnsureAttachmentCheck(t *testing.T) {
	r := newWatcherRegistry()
	t.Cleanup(r.CloseAll)

	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)

	checking := make(chan struct{})
	proceed := make(chan struct{})
	release := r.SetAttachments(func(_ context.Context, candidate string) (bool, error) {
		if candidate == root {
			close(checking)
			<-proceed
		}
		return true, nil
	})
	defer release()

	done := make(chan struct{})
	go func() {
		r.ensure(t.Context(), root, true)
		close(done)
	}()

	<-checking
	r.CloseRoot(root)
	close(proceed)
	<-done

	if cov := r.Coverage(root); cov.Watching {
		t.Fatalf("in-flight Ensure reopened watch after concurrent CloseRoot: %+v", cov)
	}
}

func TestReleasedRootStaysRefusedAcrossWatcherLifetimes(t *testing.T) {
	var lifetime streamLifetimes
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)

	releaseAuthority := lifetime.attachments.set(func(context.Context, string) (bool, error) {
		return false, nil
	})
	defer releaseAuthority()

	releaseFirst := lifetime.acquire()
	lifetime.registry().ReleaseRoot(root)
	testutil.FailErr(t, "release first lifetime", releaseFirst(t.Context()))

	releaseSecond := lifetime.acquire()
	t.Cleanup(func() {
		_ = releaseSecond(context.Background())
	})

	lifetime.registry().Ensure(t.Context(), root)
	if cov := lifetime.registry().Coverage(root); cov.Watching {
		t.Fatalf("released root opened a watch after watcher lifetime reset: %+v", cov)
	}
}
