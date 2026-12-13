package discovery

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

// Counts are per provider: a fetch, a caller joined to it, a fresh cached
// read, and a failed fetch of another listing from the same provider.
func TestDiscoveryCountsFetchesJoinsHitsAndErrorsPerProvider(t *testing.T) {
	const provider = "work-count-provider"
	now := time.Unix(1_700_000_000, 0)
	c := NewCache(func() time.Time { return now }, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", c.Close(context.Background())) })
	counts := func() [4]int64 {
		return [4]int64{discoveryFetches.Count(provider), discoveryJoins.Count(provider),
			discoveryCacheHits.Count(provider), discoveryErrors.Count(provider)}
	}
	flightFor := func(key string) *discoveryFlight {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.flights[key]
	}
	before := counts()

	listing := provider + "\x00models"
	release := make(chan struct{})
	c.Refresh(t.Context(), listing, func(context.Context) ([]modelinfo.Entry, error) {
		<-release
		return []modelinfo.Entry{{ID: "m"}}, nil
	})
	flight := flightFor(listing)
	c.Refresh(t.Context(), listing, func(context.Context) ([]modelinfo.Entry, error) {
		t.Fatal("a joined refresh fetched again")
		return nil, nil
	})
	close(release)
	<-flight.done
	if _, err := c.Load(t.Context(), listing, nil); err != nil {
		t.Fatalf("cached load: %v", err)
	}

	failing := provider + "\x00other"
	c.Refresh(t.Context(), failing, func(context.Context) ([]modelinfo.Entry, error) {
		return nil, errors.New("listing refused")
	})
	if pending := flightFor(failing); pending != nil {
		<-pending.done
	}
	c.workers.Wait()

	after := counts()
	want := [4]int64{2, 1, 1, 1}
	for i, name := range []string{"fetches", "joins", "cache hits", "errors"} {
		if got := after[i] - before[i]; got != want[i] {
			t.Fatalf("%s counted %d, want %d", name, got, want[i])
		}
	}
}

// A caller that waits on a listing fetch counts one discovery wait for its
// operation; a fresh cached listing costs none, and the fetch itself runs
// detached from the caller's operation.
func TestDiscoveryLoadCountsFetchWaitsPerOperation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := NewCache(func() time.Time { return now }, nil)
	t.Cleanup(func() { testutil.FailErr(t, "close discovery", c.Close(context.Background())) })
	ctx := workcount.Operation(t.Context(), "discovery-wait-test")
	waits := workcount.For("blocking_waits")
	key := "discovery-wait-test." + string(workcount.WaitDiscoveryFetch)
	fetchedUnder := make(chan string, 1)
	if _, err := c.Load(ctx, "discovery-wait-provider\x00models", func(fetchCtx context.Context) ([]modelinfo.Entry, error) {
		fetchedUnder <- workcount.OperationOf(fetchCtx)
		return []modelinfo.Entry{{ID: "m"}}, nil
	}); err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := <-fetchedUnder; got != workcount.Background {
		t.Fatalf("the shared fetch ran under %q, want %q", got, workcount.Background)
	}
	if got := waits.Count(key); got != 1 {
		t.Fatalf("a load that fetched counted %d discovery waits, want 1", got)
	}
	if _, err := c.Load(ctx, "discovery-wait-provider\x00models", nil); err != nil {
		t.Fatalf("cached load: %v", err)
	}
	if got := waits.Count(key); got != 1 {
		t.Fatalf("a cached load added a discovery wait (%d in all)", got)
	}
}
