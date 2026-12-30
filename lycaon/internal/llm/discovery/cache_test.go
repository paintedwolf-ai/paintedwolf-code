package discovery

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestDiscoveryRefreshSharesWorkAndKeepsUsableSnapshot(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := NewCache(func() time.Time { return now }, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", c.Close(context.Background())) })
	failed := errors.New("catalog unavailable")
	c.Put("provider", []modelinfo.Entry{{ID: "old"}}, nil)
	c.Put("provider", nil, failed)
	now = now.Add(ErrorRetryDelay)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	fetch := func(ctx context.Context) ([]modelinfo.Entry, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return []modelinfo.Entry{{ID: "new"}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for range 20 {
		c.Refresh(t.Context(), "provider", fetch)
	}
	<-started
	models, present, valid, err := c.Snapshot("provider")
	if !errors.Is(err, failed) || !present || valid || len(models) != 1 || models[0].ID != "old" {
		t.Fatalf("retried catalog=%+v present=%v valid=%v err=%v", models, present, valid, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := c.Load(ctx, "provider", fetch); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled reader: %v", err)
	}
	close(release)
	models, err = c.Load(t.Context(), "provider", fetch)
	testutil.FailErr(t, "join catalog refresh", err)
	if calls.Load() != 1 || len(models) != 1 || models[0].ID != "new" {
		t.Fatalf("calls=%d catalog=%+v", calls.Load(), models)
	}
}

func TestDiscoveryInvalidationRejectsInFlightResult(t *testing.T) {
	c := NewCache(nil, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", c.Close(context.Background())) })
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	old, _ := c.start(t.Context(), "provider\x00generation", func(context.Context) ([]modelinfo.Entry, error) {
		close(started)
		<-release
		return []modelinfo.Entry{{ID: "old"}}, nil
	})
	<-started
	c.Invalidate("provider")
	models, err := c.Load(t.Context(), "provider\x00generation", func(context.Context) ([]modelinfo.Entry, error) {
		return []modelinfo.Entry{{ID: "new"}}, nil
	})
	testutil.FailErr(t, "load new generation", err)
	unblock()
	<-old.done
	if len(models) != 1 || models[0].ID != "new" {
		t.Fatal("new request joined invalidated discovery")
	}
	models, fresh, err := c.Get("provider\x00generation")
	testutil.FailErr(t, "read new generation", err)
	if !fresh || len(models) != 1 || models[0].ID != "new" {
		t.Fatal("old discovery overwrote the new generation")
	}
}

func TestDiscoveryFailureRetainsUsableMetadataButFailsFreshRead(t *testing.T) {
	c := NewCache(nil, nil)
	c.Put("provider", []modelinfo.Entry{{ID: "known"}}, nil)
	failed := errors.New("catalog unavailable")
	c.Put("provider", nil, failed)
	models, _, _, err := c.Snapshot("provider")
	if !errors.Is(err, failed) || len(models) != 1 || models[0].ID != "known" {
		t.Fatal("transient refresh failure erased the last usable catalog")
	}
	models, fresh, err := c.Get("provider")
	if !fresh || !errors.Is(err, failed) || len(models) != 0 {
		t.Fatal("fresh read hid discovery failure")
	}
	c.Invalidate("provider")
	if models, present, _, _ := c.Snapshot("provider"); present || len(models) != 0 {
		t.Fatal("explicit invalidation retained old model authority")
	}
}

func TestDiscoveryCloseCancelsAndDrainsRefresh(t *testing.T) {
	c := NewCache(nil, nil)
	started := make(chan struct{})
	canceled := make(chan struct{})
	release := make(chan struct{})
	c.Refresh(t.Context(), "provider", func(ctx context.Context) ([]modelinfo.Entry, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		<-release
		return nil, ctx.Err()
	})
	<-started
	closeDone := make(chan error, 1)
	go func() {
		closeDone <- c.Close(t.Context())
	}()
	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("Close did not cancel in-flight refresh")
	}
	select {
	case err := <-closeDone:
		close(release)
		t.Fatalf("Close returned (%v) before in-flight refresh ended", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-closeDone:
		testutil.FailErr(t, "stop discovery refresh", err)
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after in-flight refresh ended")
	}
	_, err := c.Load(t.Context(), "provider", func(context.Context) ([]modelinfo.Entry, error) {
		t.Error("discovery restarted after shutdown")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("closed discovery: %v", err)
	}
}

func TestDiscoveryCacheReturnsCachedFailure(t *testing.T) {
	cache := NewCache(nil, nil)
	want := errors.New("unauthorized")
	cache.Put("provider", nil, want)

	models, ok, gotErr := cache.Get("provider")
	if !ok || !errors.Is(gotErr, want) || len(models) != 0 {
		t.Fatalf("get = (%v, %v, %v), want cached failure", models, gotErr, ok)
	}
}

func TestDiscoverySuccessStaysValidUntilInvalidated(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := NewCache(func() time.Time { return now }, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", c.Close(context.Background())) })
	var calls atomic.Int32
	fetch := func(context.Context) ([]modelinfo.Entry, error) {
		calls.Add(1)
		return []modelinfo.Entry{{ID: "model"}}, nil
	}
	const key = "provider\x00generation"
	_, err := c.Load(t.Context(), key, fetch)
	testutil.FailErr(t, "initial discovery", err)
	now = now.Add(24 * time.Hour)
	if _, present, valid, _ := c.Snapshot(key); !present || !valid {
		t.Fatalf("successful catalog present=%v valid=%v after time passed", present, valid)
	}
	_, err = c.Load(t.Context(), key, fetch)
	testutil.FailErr(t, "read valid catalog", err)
	if got := calls.Load(); got != 1 {
		t.Fatalf("fetches = %d after time passed, want 1", got)
	}
	c.Invalidate("provider")
	_, err = c.Load(t.Context(), key, fetch)
	testutil.FailErr(t, "discovery after invalidation", err)
	if got := calls.Load(); got != 2 {
		t.Fatalf("fetches = %d after invalidation, want 2", got)
	}
}

func TestDiscoveryFailureRetriesAfterDelayNotOnEveryRead(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := NewCache(func() time.Time { return now }, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", c.Close(context.Background())) })
	var calls atomic.Int32
	failed := errors.New("catalog unavailable")
	fetch := func(context.Context) ([]modelinfo.Entry, error) {
		if calls.Add(1) == 1 {
			return nil, failed
		}
		return []modelinfo.Entry{{ID: "model"}}, nil
	}
	for range 5 {
		if _, err := c.Load(t.Context(), "provider", fetch); !errors.Is(err, failed) {
			t.Fatalf("read within retry delay: %v", err)
		}
		now = now.Add(ErrorRetryDelay / 10)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("fetches within retry delay = %d, want 1", got)
	}
	now = now.Add(ErrorRetryDelay)
	models, err := c.Load(t.Context(), "provider", fetch)
	testutil.FailErr(t, "retry after delay", err)
	if got := calls.Load(); got != 2 || len(models) != 1 {
		t.Fatalf("fetches after retry delay = %d, models=%+v", got, models)
	}
	now = now.Add(time.Hour)
	if _, err := c.Load(t.Context(), "provider", fetch); err != nil || calls.Load() != 2 {
		t.Fatalf("recovered catalog refetched: calls=%d err=%v", calls.Load(), err)
	}
}

// A lasting listing failure stays until invalidated; other failures retry.
func TestLastingListingsChangeOnlyByInvalidation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := NewCache(func() time.Time { return now }, func(key string) bool { return key == "host" })
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", c.Close(context.Background())) })
	c.Put("host", nil, errors.New("runtime unavailable"))
	c.Put("remote", nil, errors.New("endpoint unavailable"))
	now = now.Add(2 * ErrorRetryDelay)
	if _, _, valid, err := c.Snapshot("host"); !valid || err == nil {
		t.Fatal("a failed lasting fetch was retried with time")
	}
	if _, _, valid, _ := c.Snapshot("remote"); valid {
		t.Fatal("a failed remote fetch was never retried")
	}
	c.Invalidate("host")
	if _, present, _, _ := c.Snapshot("host"); present {
		t.Fatal("invalidation kept a lasting listing")
	}
}
