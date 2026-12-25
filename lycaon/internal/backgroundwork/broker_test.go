package backgroundwork

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
)

func waitForPending(t *testing.T, broker *Broker, want int) {
	t.Helper()
	testutil.WaitFor(t, fmt.Sprintf("pending work reaches %d", want), func() bool {
		broker.mu.Lock()
		defer broker.mu.Unlock()
		return len(broker.pending) == want
	})
}

// requireQueued shows that b does not admit req, then abandons it.
func requireQueued(t *testing.T, b *Broker, req Request) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	refused := make(chan error, 1)
	go func() {
		release, err := b.Acquire(ctx, req)
		if release != nil {
			release()
		}
		refused <- err
	}()
	waitForPending(t, b, 1)
	cancel()
	if err := <-refused; !errors.Is(err, context.Canceled) {
		t.Fatalf("abandoned claim = %v, want its cancellation", err)
	}
	waitForPending(t, b, 0)
}

func TestBrokerPrioritizesInteractiveWaiter(t *testing.T) {
	b := New(map[Resource]Limits{ResourceIO: {Total: 1}})
	release, err := b.Acquire(t.Context(), Request{Resources: []Resource{ResourceIO}})
	testutil.FailErr(t, "occupy io", err)
	order := make(chan string, 2)
	acquire := func(name string, priority Priority) {
		go func() {
			done, acquireErr := b.Acquire(t.Context(), Request{Priority: priority, Resources: []Resource{ResourceIO}})
			if acquireErr != nil {
				order <- acquireErr.Error()
				return
			}
			order <- name
			done()
		}()
	}
	acquire("proactive", PriorityProactive)
	waitForPending(t, b, 1)
	acquire("interactive", PriorityInteractive)
	waitForPending(t, b, 2)
	release()
	if got := <-order; got != "interactive" {
		t.Fatalf("first grant = %q want interactive", got)
	}
}

func TestBrokerSupersedesOlderQueuedEpoch(t *testing.T) {
	b := New(map[Resource]Limits{ResourceMetadata: {Total: 1}})
	release, err := b.Acquire(t.Context(), Request{Resources: []Resource{ResourceMetadata}})
	testutil.FailErr(t, "occupy metadata", err)
	older := make(chan error, 1)
	go func() {
		_, acquireErr := b.Acquire(t.Context(), Request{
			Key: "root:catalog", Epoch: 1, Resources: []Resource{ResourceMetadata},
		})
		older <- acquireErr
	}()
	waitForPending(t, b, 1)
	newer := make(chan error, 1)
	go func() {
		done, acquireErr := b.Acquire(t.Context(), Request{
			Key: "root:catalog", Epoch: 2, Resources: []Resource{ResourceMetadata},
		})
		if done != nil {
			done()
		}
		newer <- acquireErr
	}()
	if got := <-older; !errors.Is(got, ErrSuperseded) {
		t.Fatalf("older error = %v want superseded", got)
	}
	release()
	if got := <-newer; got != nil {
		t.Fatalf("newer error = %v", got)
	}
}

func TestBrokerPerLaneCapacityAdmitsDistinctLanes(t *testing.T) {
	b := New(map[Resource]Limits{ResourceMetadata: {Total: 4, PerLane: 1}})
	first, err := b.Acquire(t.Context(), Request{Lane: "/a", Resources: []Resource{ResourceMetadata}})
	testutil.FailErr(t, "occupy lane a", err)
	defer first()

	other, err := b.Acquire(t.Context(), Request{Lane: "/b", Resources: []Resource{ResourceMetadata}})
	testutil.FailErr(t, "acquire lane b", err)
	defer other()

	requireQueued(t, b, Request{Lane: "/a", Resources: []Resource{ResourceMetadata}})
}

func TestProcessDirectoryEnumerationCapacity(t *testing.T) {
	b := New(map[Resource]Limits{ResourceDirectory: {Total: 8, PerLane: 4}})
	releases := make([]func(), 0, 4)
	for range 4 {
		release, err := b.Acquire(t.Context(), Request{Lane: "/root-a", Resources: []Resource{ResourceDirectory}})
		testutil.FailErr(t, "acquire root a directory slot", err)
		releases = append(releases, release)
	}
	requireQueued(t, b, Request{Lane: "/root-a", Resources: []Resource{ResourceDirectory}})
	for range 4 {
		release, err := b.Acquire(t.Context(), Request{Lane: "/root-b", Resources: []Resource{ResourceDirectory}})
		testutil.FailErr(t, "acquire root b directory slot", err)
		releases = append(releases, release)
	}
	requireQueued(t, b, Request{Lane: "/root-c", Resources: []Resource{ResourceDirectory}})
	for _, release := range releases {
		release()
	}
}

func TestBrokerAgesProactiveAheadOfLaterInteractive(t *testing.T) {
	b := New(map[Resource]Limits{ResourceIO: {Total: 1}})
	release, err := b.Acquire(t.Context(), Request{Resources: []Resource{ResourceIO}})
	testutil.FailErr(t, "occupy io", err)

	order := make(chan string, 2)
	acquire := func(name string, priority Priority) {
		go func() {
			done, acquireErr := b.Acquire(t.Context(), Request{Priority: priority, Resources: []Resource{ResourceIO}})
			if acquireErr != nil {
				order <- acquireErr.Error()
				return
			}
			order <- name
			done()
		}()
	}
	acquire("proactive", PriorityProactive)
	waitForPending(t, b, 1)

	// The proactive waiter has now queued long enough to earn both bands.
	b.mu.Lock()
	b.now = func() time.Time { return time.Now().Add(2 * AgingInterval) }
	b.mu.Unlock()

	acquire("interactive", PriorityInteractive)
	waitForPending(t, b, 2)
	release()
	if got := <-order; got != "proactive" {
		t.Fatalf("first grant = %q, want the aged proactive waiter", got)
	}
}

func TestBrokerReservesWeightedCPUCapacity(t *testing.T) {
	b := New(map[Resource]Limits{ResourceCPU: {Total: 4}})
	releaseHeavy, err := b.Acquire(t.Context(), Request{
		Resources: []Resource{ResourceCPU}, Units: map[Resource]int{ResourceCPU: 3},
	})
	testutil.FailErr(t, "acquire heavy CPU work", err)
	defer releaseHeavy()

	releaseLight, err := b.Acquire(t.Context(), Request{
		Resources: []Resource{ResourceCPU}, Units: map[Resource]int{ResourceCPU: 1},
	})
	testutil.FailErr(t, "acquire remaining CPU unit", err)
	defer releaseLight()

	requireQueued(t, b, Request{Resources: []Resource{ResourceCPU}, Units: map[Resource]int{ResourceCPU: 2}})
}

func TestBrokerOversizedCPURequestRunsAlone(t *testing.T) {
	b := New(map[Resource]Limits{ResourceCPU: {Total: 2}})
	release, err := b.Acquire(t.Context(), Request{
		Resources: []Resource{ResourceCPU}, Units: map[Resource]int{ResourceCPU: 8},
	})
	testutil.FailErr(t, "acquire oversized CPU work", err)
	b.mu.Lock()
	used := b.used[pool{resource: ResourceCPU}]
	b.mu.Unlock()
	if used != 2 {
		t.Fatalf("reserved CPU units = %d want host capacity 2", used)
	}
	release()
}

// Each volume has the whole limit, and a lane its share of each volume.
func TestVolumesDoNotShareCapacity(t *testing.T) {
	b := New(map[Resource]Limits{ResourceDirectory: {Total: 2, PerLane: 1, PerVolume: true}})
	request := func(volume, lane string) Request {
		return Request{Volume: volume, Lane: lane, Resources: []Resource{ResourceDirectory}}
	}
	admitted := func(volume, lane string) bool {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		release, err := b.Acquire(ctx, request(volume, lane))
		if err == nil {
			release()
		}
		return err == nil
	}
	var held []func()
	for _, lane := range []string{"one", "two"} {
		release, err := b.Acquire(t.Context(), request("unreachable", lane))
		testutil.FailErr(t, "fill a volume", err)
		held = append(held, release)
	}
	if admitted("unreachable", "three") {
		t.Fatal("a full volume admitted a third request")
	}
	if admitted("", "one") {
		t.Fatal("work that names no volume took capacity of its own")
	}
	if !admitted("disk", "one") || !admitted("disk", "three") {
		t.Fatal("a full volume held back another one")
	}
	for _, release := range held {
		release()
	}
	if !admitted("unreachable", "one") {
		t.Fatal("a volume kept its capacity after every release")
	}
	if len(b.used)+len(b.backgroundUsed)+len(b.laneUsed) != 0 {
		t.Fatalf("an idle broker still counts %v %v %v", b.used, b.backgroundUsed, b.laneUsed)
	}
}
