package repochange

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func newWatcherRegistry() *watcherRegistry {
	return newWatcherRegistryWithAttachments(&attachmentRegistry{})
}

func (r *watcherRegistry) SetAttachments(attached Attachments) func() {
	if r == nil {
		return func() {}
	}
	return r.attachments.set(attached)
}

func TestWatcherRegistryWatchesOnlyAttachedRootsAndReattaches(t *testing.T) {
	r := newWatcherRegistry()
	t.Cleanup(r.CloseAll)

	attached, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve attached", err)
	detached, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve detached", err)
	unknown, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve unknown", err)

	var mu sync.Mutex
	held := map[string]bool{attached: true}

	refusing := r.SetAttachments(func(context.Context, string) (bool, error) {
		return false, errors.New("registry closed")
	})
	release := r.SetAttachments(func(_ context.Context, root string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return held[root], nil
	})

	r.Ensure(t.Context(), attached)
	r.Ensure(t.Context(), detached)
	if !r.Coverage(attached).Watching {
		t.Fatal("attached root was not watched")
	}
	if r.Coverage(detached).Watching {
		t.Fatal("detached root opened a watch while authority reported it unattached")
	}

	// Re-attaching a previously detached root makes it watchable again.
	mu.Lock()
	held[detached] = true
	mu.Unlock()
	r.Ensure(t.Context(), detached)
	if !r.Coverage(detached).Watching {
		t.Fatal("re-attached root was not watchable again")
	}

	// Releasing all authorities restores open-by-default behavior.
	release()
	refusing()
	r.Ensure(t.Context(), unknown)
	if !r.Coverage(unknown).Watching {
		t.Fatal("root was not watched after all attachment authorities were released")
	}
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
		r.Ensure(t.Context(), root)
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

func TestSetAttachmentsSurvivesWatcherLifetimeReset(t *testing.T) {
	var lifetime streamLifetimes
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)

	releaseAuthority := lifetime.attachments.set(func(context.Context, string) (bool, error) {
		return false, nil
	})
	defer releaseAuthority()

	releaseFirst := lifetime.acquire()
	testutil.FailErr(t, "release first lifetime", releaseFirst(t.Context()))

	releaseSecond := lifetime.acquire()
	t.Cleanup(func() {
		_ = releaseSecond(context.Background())
	})

	lifetime.registry().Ensure(t.Context(), root)
	if cov := lifetime.registry().Coverage(root); cov.Watching {
		t.Fatalf("unattached root opened a watch after watcher lifetime reset: %+v", cov)
	}
}
