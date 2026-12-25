package git

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

// heldRead keeps each read running until its context ends.
type heldRead struct {
	entered chan struct{}
	calls   atomic.Int32
	ended   atomic.Int32
}

func (r *heldRead) hold(ctx context.Context) error {
	r.calls.Add(1)
	r.entered <- struct{}{}
	<-ctx.Done()
	r.ended.Add(1)
	return ctx.Err()
}

func (r *heldRead) Status(ctx context.Context, _ string) (*GitStatus, error) {
	return nil, r.hold(ctx)
}

func (r *heldRead) Log(ctx context.Context, _ string, _ GitLogOpts) ([]GitCommit, error) {
	return nil, r.hold(ctx)
}

func (r *heldRead) probe(ctx context.Context, _ string) (string, bool, bool) {
	_ = r.hold(ctx)
	return "", false, false
}

func TestCacheCloseEndsBackgroundReadsAndRefusesLaterOnes(t *testing.T) {
	type backgroundCache struct {
		refresh func(*testing.T)
		close   func(context.Context) error
	}
	dir, roots := t.TempDir(), testRoots(t, 1)
	for name, build := range map[string]func(*heldRead) backgroundCache{
		"status": func(read *heldRead) backgroundCache {
			cache := NewStatusCache(read)
			return backgroundCache{close: cache.Close, refresh: func(t *testing.T) {
				_, _, err := cache.PeekOrRevalidate(t.Context(), dir)
				testutil.FailErr(t, "peek status", err)
			}}
		},
		"repository set": func(read *heldRead) backgroundCache {
			cache := NewRepoSetCache(time.Second, withToplevelProbe(read.probe))
			return backgroundCache{close: cache.Close, refresh: func(t *testing.T) {
				cache.PeekOrRevalidate(t.Context(), "p", 1, roots)
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			read := &heldRead{entered: make(chan struct{}, 1)}
			cache := build(read)
			cache.refresh(t)
			testutil.Receive(t, "the background read starts", read.entered)
			testutil.FailErr(t, "close cache", cache.close(t.Context()))
			if read.ended.Load() != 1 {
				t.Fatal("the background read was still running when the cache had closed")
			}
			cache.refresh(t)
			testutil.FailErr(t, "close cache again", cache.close(t.Context()))
			if calls := read.calls.Load(); calls != 1 {
				t.Fatalf("background reads = %d, want only the one before the close", calls)
			}
		})
	}
}
