package backgroundwork

import (
	"testing"
	"testing/synctest"

	"github.com/lycaon/lycaon/internal/testutil"
)

// Every grant counts as acquired for each resource it holds; only a grant not
// given when first requested counts as waited.
func TestBrokerCountsAcquiredAndWaitedGrantsPerResource(t *testing.T) {
	b := New(map[Resource]Limits{ResourceIO: {Total: 1}, ResourceCPU: {Total: 2}})
	count := func() (ioAcquired, ioWaited, cpuAcquired, cpuWaited int64) {
		return brokerAcquired.Count(string(ResourceIO)), brokerWaited.Count(string(ResourceIO)),
			brokerAcquired.Count(string(ResourceCPU)), brokerWaited.Count(string(ResourceCPU))
	}
	ioAcquired, ioWaited, cpuAcquired, cpuWaited := count()
	release, err := b.Acquire(t.Context(), Request{Resources: []Resource{ResourceIO, ResourceCPU}})
	testutil.FailErr(t, "occupy io and cpu", err)
	granted := make(chan func(), 1)
	go func() {
		next, acquireErr := b.Acquire(t.Context(), Request{Resources: []Resource{ResourceIO}})
		testutil.FailErr(t, "queued io", acquireErr)
		granted <- next
	}()
	waitForPending(t, b, 1)
	release()
	(<-granted)()
	nowIOAcquired, nowIOWaited, nowCPUAcquired, nowCPUWaited := count()
	if got := nowIOAcquired - ioAcquired; got != 2 {
		t.Fatalf("two io grants counted %d", got)
	}
	if got := nowIOWaited - ioWaited; got != 1 {
		t.Fatalf("one queued io grant counted %d waited", got)
	}
	if nowCPUAcquired-cpuAcquired != 1 || nowCPUWaited != cpuWaited {
		t.Fatalf("one immediate cpu grant counted %d acquired and %d waited", nowCPUAcquired-cpuAcquired, nowCPUWaited-cpuWaited)
	}
}

// A grant that waited although its request fit when made counts as delayed
// with a free slot; one that waited for capacity does not. The peak counts
// every request holding or awaiting the resource at once.
func TestBrokerCountsDelayedFreeGrantsAndPeakRequesters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		resource := Resource("delayed-free-slot-test")
		b := New(map[Resource]Limits{resource: {Total: 2, InteractiveReserve: 1}})
		holder, err := b.Acquire(t.Context(), Request{Priority: PriorityProactive, Resources: []Resource{resource}})
		testutil.FailErr(t, "occupy background capacity", err)
		interests := &PriorityGroup{}
		promoted := make(chan func(), 1)
		go func() {
			next, acquireErr := b.Acquire(t.Context(), Request{Priority: PriorityProactive, Interests: interests, Resources: []Resource{resource}})
			testutil.FailErr(t, "queued background request", acquireErr)
			promoted <- next
		}()
		// The aging timer is fake time, so the queued request stays background
		// until its interest is promoted.
		synctest.Wait()
		removeInterest := interests.Add(PriorityInteractive)
		defer removeInterest()
		delayed := make(chan func(), 1)
		go func() {
			next, acquireErr := b.Acquire(t.Context(), Request{Priority: PriorityInteractive, Resources: []Resource{resource}})
			testutil.FailErr(t, "interactive request that fit when made", acquireErr)
			delayed <- next
		}()
		(<-promoted)()
		holder()
		(<-delayed)()
		if got := brokerDelayedFree.Count(string(resource)); got != 1 {
			t.Fatalf("one grant delayed with a free slot counted %d", got)
		}
		if got := brokerWaited.Count(string(resource)); got != 2 {
			t.Fatalf("two waited grants counted %d", got)
		}
		if got := brokerPeakRequesters.Count(string(resource)); got != 3 {
			t.Fatalf("three concurrent requesters peaked at %d", got)
		}
		release, err := b.Acquire(t.Context(), Request{Resources: []Resource{resource}})
		testutil.FailErr(t, "acquire after every release", err)
		release()
		if got := brokerPeakRequesters.Count(string(resource)); got != 3 {
			t.Fatalf("peak moved to %d after requesters left", got)
		}
	})
}
