package backgroundwork

import (
	"testing"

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
