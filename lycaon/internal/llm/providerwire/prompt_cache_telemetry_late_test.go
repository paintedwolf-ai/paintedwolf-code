package providerwire

import (
	"testing"
	"time"
)

func TestLateOlderResponseDoesNotClearPromptCacheWindowOrAlert(t *testing.T) {
	f := newCacheFixture()
	f.usage.CacheReadInputTokens = 0
	for range promptCacheWindowSize + 1 {
		f.note()
	}
	scope := PromptCacheScope("provider", f.req.Model, f.req.Debug)
	scope.CacheNamespace = cacheNamespaceKey(scope, f.req, f.policy)
	key := promptCacheScopeKey(scope)
	stBefore, ok := f.tracker.sessions.Load(key)
	if !ok {
		t.Fatal("expected tracked session stats")
	}
	if stBefore.count != promptCacheWindowSize || stBefore.alert != "no_reads_reported" {
		t.Fatalf("precondition failed: count=%d alert=%q", stBefore.count, stBefore.alert)
	}

	// Deliver a late older response whose started time precedes st.started and fails comparison.
	lateStarted := f.now.Add(-30 * time.Second)
	lateObs := f.tracker.note(scope, f.req, f.policy, f.usage, lateStarted, lateStarted.Add(time.Second), true)
	if !lateObs.LateResponse {
		t.Fatalf("expected LateResponse=true, got %+v", lateObs)
	}

	stAfter, _ := f.tracker.sessions.Load(key)
	if stAfter.count != promptCacheWindowSize {
		t.Fatalf("late older response cleared sample window: count=%d, want %d", stAfter.count, promptCacheWindowSize)
	}
	if stAfter.alert != "no_reads_reported" {
		t.Fatalf("late older response cleared alert: alert=%q, want %q", stAfter.alert, "no_reads_reported")
	}
}
