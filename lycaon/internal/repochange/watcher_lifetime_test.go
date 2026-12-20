package repochange

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
)

func TestWatcherLifetimeKeepsStreamsUntilFinalLease(t *testing.T) {
	var lifetime streamLifetimes
	root := t.TempDir()
	old, current := lifetime.acquire(), lifetime.acquire()
	t.Cleanup(func() { _ = old(context.Background()) })
	t.Cleanup(func() { _ = current(context.Background()) })
	lifetime.registry().Ensure(t.Context(), root)
	first := lifetime.registry().Coverage(root)
	if !first.Watching || !first.SameContinuity(first) {
		t.Fatal("fixture did not start physical stream")
	}
	if err := old(t.Context()); err != nil {
		t.Fatalf("release old watcher lease: %v", err)
	}
	if err := old(t.Context()); err != nil {
		t.Fatalf("release old watcher lease: %v", err)
	}
	if currentStream := lifetime.registry().Coverage(root); !currentStream.Watching || !first.SameContinuity(currentStream) {
		t.Fatal("old engine stopped current engine stream")
	}
	if err := current(t.Context()); err != nil {
		t.Fatalf("release current watcher lease: %v", err)
	}
	if err := current(t.Context()); err != nil {
		t.Fatalf("release current watcher lease: %v", err)
	}
	if retired := lifetime.registry().Coverage(root); retired.Watching || retired.SameContinuity(first) || retired.SameContinuity(retired) {
		t.Fatal("final engine left physical stream alive")
	}
	lifetime.registry().Ensure(t.Context(), root)
	if lifetime.registry().Coverage(root).Watching {
		t.Fatal("retired engine admitted a new physical stream")
	}
	renewed := lifetime.acquire()
	t.Cleanup(func() { _ = renewed(context.Background()) })
	lifetime.registry().Ensure(t.Context(), root)
	if replacement := lifetime.registry().Coverage(root); !replacement.Watching || first.SameContinuity(replacement) {
		t.Fatal("new engine did not reopen stream admission")
	}
}

func TestFinalWatcherLeaseSettlesAcceptedChangesAcrossRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lifetime streamLifetimes
		root := t.TempDir()
		releaseOld := lifetime.acquire()
		entered, finish := make(chan struct{}), make(chan struct{})
		t.Cleanup(RegisterObserver(func(_ context.Context, event Event) {
			if event.ProjectDir == root {
				close(entered)
				<-finish
			}
		}))
		lifetime.registry().debounce.NotifyWorktree(t.Context(), root, []string{"accepted"}, SourceMutation)
		epoch := CurrentEpoch(root)
		settled := make(chan error, 1)
		go func() { settled <- releaseOld(t.Context()) }()
		<-entered
		releaseNew := lifetime.acquire()
		if CurrentEpoch(root) != epoch {
			t.Fatal("restarting streams reset the process epoch")
		}
		synctest.Wait()
		select {
		case err := <-settled:
			t.Fatalf("old lease returned before delivery completed: %v", err)
		default:
		}
		close(finish)
		if err := <-settled; err != nil {
			t.Fatalf("release retired stream generation: %v", err)
		}
		if err := releaseNew(t.Context()); err != nil {
			t.Fatalf("release new stream generation: %v", err)
		}
	})
}

func TestWatcherRetirementCanRetryCanceledJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var lifetime streamLifetimes
		release := lifetime.acquire()
		root := t.TempDir()
		entered, finish := make(chan struct{}), make(chan struct{})
		t.Cleanup(RegisterObserver(func(_ context.Context, event Event) {
			if event.ProjectDir == root {
				close(entered)
				<-finish
			}
		}))
		refs := &refObserver{root: root, work: &lifetime.registry().work}
		refs.schedule(t.Context())
		<-entered
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if err := release(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled retirement = %v, want context cancellation", err)
		}
		close(finish)
		if err := release(t.Context()); err != nil {
			t.Fatalf("retry watcher retirement: %v", err)
		}
	})
}

func TestWatchContinuityChangesOnlyOnTruncationRecovery(t *testing.T) {
	w := &worktreeWatcher{stream: nextWatchContinuity.Add(1)}
	read := func() WatchCoverage {
		w.mu.Lock()
		defer w.mu.Unlock()
		return w.coverageLocked()
	}
	original := read()
	w.setTruncated(0)
	if !read().SameContinuity(original) {
		t.Fatal("healthy reseed replaced coverage")
	}
	w.noteUnwatchedDir()
	w.setTruncated(2)
	if gap := read(); gap.Complete || gap.Truncated != 2 {
		t.Fatalf("uncovered=%+v", gap)
	}
	w.setTruncated(0)
	recovered := read()
	if !recovered.Complete || recovered.Continuity() == 0 || recovered.SameContinuity(original) {
		t.Fatalf("coverage gap invisible: %+v -> %+v", original, recovered)
	}
	w.setTruncated(0)
	if !read().SameContinuity(recovered) {
		t.Fatal("stable recovery replaced coverage")
	}
}

func TestTryCoverageObservesTruncationReplacementAndContention(t *testing.T) {
	root := t.TempDir()
	r := newWatcherRegistry()
	l := &streamLifetimes{current: r}
	first := &worktreeWatcher{root: root, opened: Epoch{BootID: "test", Value: 1}}
	r.byDir[root] = first
	for _, lock := range []interface {
		Lock()
		Unlock()
	}{l, &r.mu, &first.mu} {
		lock.Lock()
		c, ok := l.tryCoverage(root)
		lock.Unlock()
		if ok || c.Complete {
			t.Fatalf("busy watch returned %+v, %v", c, ok)
		}
	}
	if c, ok := l.tryCoverage(root); !ok || !c.Complete || c.Opened != first.opened {
		t.Fatalf("watch failed to recover after release: %+v", c)
	}
	first.truncated++
	if c, ok := l.tryCoverage(root); !ok || c.Complete || c.Truncated != 1 || c.Opened != first.opened {
		t.Fatalf("unchanged epoch masked watch loss: %+v", c)
	}
	delete(r.byDir, root)
	r.replacing[root] = &replacementFence{}
	if _, ok := l.tryCoverage(root); ok {
		t.Fatal("a pending replacement appeared unwatched")
	}
	delete(r.replacing, root)
	r.byDir[root] = &worktreeWatcher{root: root, opened: Epoch{BootID: "test", Value: 2}}
	if c, ok := l.tryCoverage(root); !ok || !c.Complete || c.Opened == first.opened {
		t.Fatalf("replacement absent: %+v", c)
	}
	l.retired = true
	if c, ok := l.tryCoverage(root); !ok || c.Watching || c.Complete || c.Root != root {
		t.Fatalf("retired registry must report the root known and unwatched: %+v, %v", c, ok)
	}
}
