package llm

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/cacherefresh"
)

func TestServiceCloseReturnsContextErrorWhenCacheRefreshDoesNotFinish(t *testing.T) {
	feedCanceled := false
	feedDone := make(chan struct{})
	close(feedDone)

	// cacheRefreshDone is intentionally never closed to simulate a stuck refresh loop.
	stuckRefreshDone := make(chan struct{})
	svc := &Service{
		CacheRefresh:           cacherefresh.NewManager(nil, cacherefresh.Hooks{}),
		cacheRefreshDone:       stuckRefreshDone,
		modelFeedRefreshCancel: func() { feedCanceled = true },
		modelFeedRefreshDone:   feedDone,
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	err := svc.Close(ctx)
	if !feedCanceled {
		t.Fatal("Close must still stop model feed refresh even when cache refresh times out")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Close error = %v, want context.Canceled when cache refresh did not finish", err)
	}
}
