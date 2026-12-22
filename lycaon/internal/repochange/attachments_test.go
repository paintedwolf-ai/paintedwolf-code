package repochange

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

func TestWatcherRegistryWatchesOnlyAttachedRootsAndReattaches(t *testing.T) {
	r := newWatcherRegistry()
	t.Cleanup(r.CloseAll)

	attached, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve attached: %v", err)
	}
	detached, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve detached: %v", err)
	}
	unknown, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve unknown: %v", err)
	}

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
	if err != nil {
		t.Fatalf("resolve root: %v", err)
	}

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
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve root: %v", err)
	}
	t.Cleanup(func() { CloseRoot(root) })

	releaseAuthority := SetAttachments(func(context.Context, string) (bool, error) {
		return false, nil
	})
	defer releaseAuthority()

	releaseFirst := AcquireWatcherLifetime()
	if err := releaseFirst(t.Context()); err != nil {
		t.Fatalf("release first lifetime: %v", err)
	}

	releaseSecond := AcquireWatcherLifetime()
	t.Cleanup(func() {
		_ = releaseSecond(context.Background())
	})

	EnsureRoot(t.Context(), root)
	if cov := Coverage(root); cov.Watching {
		t.Fatalf("unattached root opened a watch after watcher lifetime reset: %+v", cov)
	}
}
