package backgroundwork

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/workcount"
)

// ProactiveShare is how many completed foreground claims admit one waiting
// proactive step while other foreground work is still in progress. Continuous
// foreground demand therefore slows proactive work without stopping it.
const ProactiveShare = 4

// brokerYieldWaited counts proactive steps that waited for foreground work.
var brokerYieldWaited = workcount.For("broker_yield_waited")

// foregroundDemand tracks user-visible work per resource and the proactive
// steps waiting behind it. Its zero value is ready to use.
type foregroundDemand struct {
	mu     sync.Mutex
	active map[Resource]int
	// earned counts foreground completions toward the next proactive step
	// within one busy period, at most one step's worth.
	earned  map[Resource]int
	waiting map[Resource][]chan struct{}
}

// Foreground records user-visible work on resource until the returned release
// runs. It never waits: a proactive step that has started finishes its bounded
// work, and one that has not started waits in Yield.
func (b *Broker) Foreground(resource Resource) func() {
	if b == nil {
		return func() {}
	}
	d := &b.demand
	d.mu.Lock()
	if d.active == nil {
		d.active = make(map[Resource]int)
		d.earned = make(map[Resource]int)
		d.waiting = make(map[Resource][]chan struct{})
	}
	d.active[resource]++
	d.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.active[resource]--
			if d.active[resource] == 0 {
				d.earned[resource] = 0
			} else {
				d.earned[resource] = min(d.earned[resource]+1, ProactiveShare)
			}
			d.admitLocked(resource)
		})
	}
}

// Yield admits one bounded proactive step on resource. It returns at once
// while no foreground work holds the resource. Otherwise the step waits until
// that work drains or until ProactiveShare foreground completions earn it a
// turn, in arrival order.
func (b *Broker) Yield(ctx context.Context, resource Resource) error {
	if err := ctx.Err(); err != nil || b == nil {
		return err
	}
	d := &b.demand
	d.mu.Lock()
	if d.active[resource] == 0 {
		d.mu.Unlock()
		return nil
	}
	if d.earned[resource] >= ProactiveShare {
		d.earned[resource] -= ProactiveShare
		d.mu.Unlock()
		return nil
	}
	turn := make(chan struct{})
	d.waiting[resource] = append(d.waiting[resource], turn)
	d.mu.Unlock()
	brokerYieldWaited.Inc(string(resource))
	select {
	case <-turn:
		return nil
	case <-ctx.Done():
		d.mu.Lock()
		if i := slices.Index(d.waiting[resource], turn); i >= 0 {
			d.waiting[resource] = slices.Delete(d.waiting[resource], i, i+1)
		}
		d.mu.Unlock()
		return ctx.Err()
	}
}

func (d *foregroundDemand) admitLocked(resource Resource) {
	queue := d.waiting[resource]
	for len(queue) > 0 {
		if d.active[resource] > 0 {
			if d.earned[resource] < ProactiveShare {
				break
			}
			d.earned[resource] -= ProactiveShare
		}
		close(queue[0])
		queue = queue[1:]
	}
	d.waiting[resource] = queue
}
