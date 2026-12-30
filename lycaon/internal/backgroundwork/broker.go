// Package backgroundwork admits expensive host work through one priority-aware broker.
package backgroundwork

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/workcount"
)

// Priority orders work from user-visible latency to speculative background work.
type Priority uint8

const (
	PriorityInteractive Priority = iota
	PriorityIntegrity
	PriorityProactive
)

// Resource is a separately bounded host bottleneck.
type Resource string

const (
	ResourceMetadata  Resource = "metadata"
	ResourceDirectory Resource = "directory"
	ResourceIO        Resource = "io"
	ResourceCPU       Resource = "cpu"
)

// ErrSuperseded means a newer epoch replaced queued work with the same key.
var ErrSuperseded = errors.New("background work superseded")

// AgingInterval is how long a waiter must queue to gain one priority band.
// Under strict priority alone a steady stream of interactive work holds a
// proactive request forever.
const AgingInterval = 750 * time.Millisecond

// Limits bound one resource. Total is its ceiling; PerLane, when positive,
// additionally bounds each distinct Request.Lane — one traversal per tree
// without making separate trees queue for each other.
type Limits struct {
	Total   int
	PerLane int
	// PerVolume counts both for each Request.Volume on its own. A volume that
	// stopped answering then holds only its own capacity.
	PerVolume bool
	// InteractiveReserve keeps capacity available while long background jobs run.
	InteractiveReserve int
}

// Request describes one admission claim. Epoch zero disables supersession.
type Request struct {
	Key      string
	Epoch    uint64
	Priority Priority
	// Interests tracks the most urgent current consumer of shared work.
	Interests *PriorityGroup
	// Lane isolates per-lane capacity. Empty shares one default lane.
	Lane string
	// Volume is the mounted volume the work reads. A resource counted per
	// volume needs it.
	Volume    string
	Resources []Resource
	// Units reserves weighted capacity for internal parallelism.
	Units map[Resource]int
}

type waiter struct {
	req        Request
	seq        uint64
	queued     time.Time
	ready      chan struct{}
	err        error
	granted    bool
	background bool
}

// effectivePriority ages a waiter one band per AgingInterval spent queueing.
func (w *waiter) effectivePriority(now time.Time) Priority {
	priority := w.req.Priority
	if w.req.Interests != nil {
		priority = w.req.Interests.Priority(priority)
	}
	bands := int(now.Sub(w.queued) / AgingInterval)
	if bands <= 0 {
		return priority
	}
	if bands >= int(priority) {
		return PriorityInteractive
	}
	return priority - Priority(bands) //nolint:gosec // G115 — bands < priority
}

// pool is the capacity a request draws from: a resource, for each volume where
// its limits say so.
type pool struct {
	resource Resource
	volume   string
}

func (b *Broker) pool(req Request, resource Resource) pool {
	if !b.limits[resource].PerVolume {
		return pool{resource: resource}
	}
	return pool{resource: resource, volume: req.Volume}
}

// Broker coordinates metadata traversal, disk streaming, and CPU-heavy work.
type Broker struct {
	mu             sync.Mutex
	limits         map[Resource]Limits
	used           map[pool]int
	backgroundUsed map[pool]int
	laneUsed       map[pool]map[string]int
	// requesters counts requests per resource from Acquire until release or failure.
	requesters map[Resource]int
	pending    []*waiter
	seq        uint64
	now        func() time.Time
	// aging is the timer that re-dispatches queued work as it ages. It runs
	// only while something is waiting.
	aging *time.Timer
	// demand holds proactive steps behind user-visible work.
	demand foregroundDemand
}

// New constructs a broker. Missing and non-positive totals disable a resource.
func New(limits map[Resource]Limits) *Broker {
	copied := make(map[Resource]Limits, len(limits))
	for resource, limit := range limits {
		if limit.Total > 0 {
			limit.InteractiveReserve = max(0, min(limit.InteractiveReserve, limit.Total-1))
			copied[resource] = limit
		}
	}
	return &Broker{
		limits: copied, used: make(map[pool]int), backgroundUsed: make(map[pool]int),
		laneUsed: make(map[pool]map[string]int), requesters: make(map[Resource]int), now: time.Now,
	}
}

var process = New(map[Resource]Limits{
	// One metadata traversal per source root, four on each volume.
	ResourceMetadata:  {Total: 4, PerLane: 1, PerVolume: true},
	ResourceDirectory: {Total: 8, PerLane: 4, PerVolume: true},
	ResourceIO:        {Total: 1},
	ResourceCPU:       {Total: processCPUCapacity(), InteractiveReserve: 1},
})

func processCPUCapacity() int {
	capacity := runtime.NumCPU() / 2
	if capacity < 2 {
		return 2
	}
	if capacity > 8 {
		return 8
	}
	return capacity
}

// Grants per resource, those not given when first requested, and those not
// given even though the request fit when made; grants released; plus the most
// requests ever holding or awaiting each resource at once.
var (
	brokerAcquired       = workcount.For("broker_acquired")
	brokerWaited         = workcount.For("broker_waited")
	brokerDelayedFree    = workcount.For("broker_delayed_with_free_slot")
	brokerPeakRequesters = workcount.For("broker_peak_requesters")
	brokerReleased       = workcount.For("broker_released")
)

// Capacity reports each enabled resource's configured capacity: the total
// under the resource's name, the share background requests compete for under
// "<resource>.background" where an interactive reserve holds some back, and
// each lane's bound under "<resource>.per_lane" where lanes are bounded. Where
// limits count per volume, the figures are those of one volume.
func (b *Broker) Capacity() map[string]int64 {
	capacity := make(map[string]int64, len(b.limits))
	for resource, limit := range b.limits {
		name := string(resource)
		capacity[name] = int64(limit.Total)
		if limit.InteractiveReserve > 0 {
			capacity[name+".background"] = int64(limit.Total - limit.InteractiveReserve)
		}
		if limit.PerLane > 0 {
			capacity[name+".per_lane"] = int64(limit.PerLane)
		}
	}
	return capacity
}

// Process returns the host-wide admission broker.
func Process() *Broker { return process }

// Acquire waits for all requested resources and returns an idempotent release.
func (b *Broker) Acquire(ctx context.Context, req Request) (func(), error) {
	if b == nil {
		return func() {}, nil
	}
	req.Resources = normalizeResources(req.Resources)
	for _, resource := range req.Resources {
		if req.Volume == "" && b.limits[resource].PerVolume {
			return nil, fmt.Errorf("background work on %s names no volume", resource)
		}
	}
	b.mu.Lock()
	b.seq++
	w := &waiter{req: req, seq: b.seq, queued: b.now(), ready: make(chan struct{})}
	if req.Key != "" && req.Epoch > 0 {
		for _, queued := range b.pending {
			if !queued.granted && queued.req.Key == req.Key && queued.req.Epoch > 0 && queued.req.Epoch < req.Epoch {
				queued.err = ErrSuperseded
				close(queued.ready)
			}
		}
	}
	fitted := b.availableLocked(req, !requestIsInteractive(req))
	for _, resource := range req.Resources {
		b.requesters[resource]++
		brokerPeakRequesters.Raise(string(resource), int64(b.requesters[resource]))
	}
	b.pending = append(b.pending, w)
	b.dispatchLocked()
	immediate := w.granted
	b.mu.Unlock()
	if !immediate {
		workcount.Waited(ctx, workcount.WaitLease)
	}

	select {
	case <-ctx.Done():
		b.mu.Lock()
		if !w.granted && w.err == nil {
			w.err = ctx.Err()
			b.removeLocked(w)
		}
		granted := w.granted
		if !granted {
			b.leaveLocked(req)
		}
		b.mu.Unlock()
		if !granted {
			return nil, ctx.Err()
		}
	case <-w.ready:
		if w.err != nil {
			b.mu.Lock()
			b.leaveLocked(req)
			b.mu.Unlock()
			return nil, w.err
		}
	}
	for _, resource := range req.Resources {
		brokerAcquired.Inc(string(resource))
		if !immediate {
			brokerWaited.Inc(string(resource))
			if fitted {
				brokerDelayedFree.Inc(string(resource))
			}
		}
	}

	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			for _, resource := range req.Resources {
				brokerReleased.Inc(string(resource))
				units := b.requestUnits(req, resource)
				from := b.pool(req, resource)
				giveBack(b.used, from, units)
				if w.background {
					giveBack(b.backgroundUsed, from, units)
				}
				b.releaseLaneLocked(from, req.Lane, units)
			}
			b.leaveLocked(req)
			b.dispatchLocked()
			b.mu.Unlock()
		})
	}, nil
}

func (b *Broker) leaveLocked(req Request) {
	for _, resource := range req.Resources {
		b.requesters[resource]--
	}
}

func (b *Broker) dispatchLocked() {
	b.compactLocked()
	now := b.now()
	sort.SliceStable(b.pending, func(i, j int) bool {
		left, right := b.pending[i].effectivePriority(now), b.pending[j].effectivePriority(now)
		if left != right {
			return left < right
		}
		return b.pending[i].seq < b.pending[j].seq
	})
	for _, w := range b.pending {
		background := !requestIsInteractive(w.req)
		if w.granted || w.err != nil || !b.availableLocked(w.req, background) {
			continue
		}
		for _, resource := range w.req.Resources {
			units := b.requestUnits(w.req, resource)
			from := b.pool(w.req, resource)
			b.used[from] += units
			if background {
				b.backgroundUsed[from] += units
			}
			b.claimLaneLocked(from, w.req.Lane, units)
		}
		w.granted = true
		w.background = background
		close(w.ready)
	}
	b.compactLocked()
	b.scheduleAgingLocked()
}

// scheduleAgingLocked runs a timer only while work is queued, so a waiter that
// outlives its band is re-sorted without waiting for the next release.
func (b *Broker) scheduleAgingLocked() {
	if len(b.pending) == 0 {
		if b.aging != nil {
			b.aging.Stop()
			b.aging = nil
		}
		return
	}
	if b.aging != nil {
		return
	}
	b.aging = time.AfterFunc(AgingInterval, func() {
		b.mu.Lock()
		b.aging = nil
		b.dispatchLocked()
		b.mu.Unlock()
	})
}

func (b *Broker) availableLocked(req Request, background bool) bool {
	for _, resource := range req.Resources {
		limit := b.limits[resource]
		units := b.requestUnits(req, resource)
		from := b.pool(req, resource)
		if limit.Total <= 0 || b.used[from]+units > limit.Total {
			return false
		}
		if background && b.backgroundUsed[from]+units > limit.Total-limit.InteractiveReserve {
			return false
		}
		if limit.PerLane > 0 && b.laneUsed[from][req.Lane]+units > limit.PerLane {
			return false
		}
	}
	return true
}

func (b *Broker) claimLaneLocked(from pool, lane string, units int) {
	if b.limits[from.resource].PerLane <= 0 {
		return
	}
	lanes := b.laneUsed[from]
	if lanes == nil {
		lanes = make(map[string]int)
		b.laneUsed[from] = lanes
	}
	lanes[lane] += units
}

// giveBack returns units to a pool and forgets an empty one, because volumes
// come and go.
func giveBack(used map[pool]int, from pool, units int) {
	if used[from] -= units; used[from] <= 0 {
		delete(used, from)
	}
}

func (b *Broker) releaseLaneLocked(from pool, lane string, units int) {
	lanes := b.laneUsed[from]
	if lanes == nil {
		return
	}
	lanes[lane] -= units
	if lanes[lane] <= 0 {
		delete(lanes, lane)
	}
	if len(lanes) == 0 {
		delete(b.laneUsed, from)
	}
}

func (b *Broker) requestUnits(req Request, resource Resource) int {
	units := req.Units[resource]
	if units <= 0 {
		units = 1
	}
	limit := b.limits[resource]
	capacity := limit.Total
	// Keep weights stable when a joined consumer later changes urgency.
	if req.Priority != PriorityInteractive {
		capacity -= limit.InteractiveReserve
	}
	if capacity > 0 && units > capacity {
		return capacity
	}
	return units
}

func requestIsInteractive(req Request) bool {
	priority := req.Priority
	if req.Interests != nil {
		priority = req.Interests.Priority(priority)
	}
	return priority == PriorityInteractive
}

func (b *Broker) compactLocked() {
	out := b.pending[:0]
	for _, w := range b.pending {
		if !w.granted && w.err == nil {
			out = append(out, w)
		}
	}
	b.pending = out
}

func (b *Broker) removeLocked(target *waiter) {
	for i, w := range b.pending {
		if w == target {
			b.pending = append(b.pending[:i], b.pending[i+1:]...)
			return
		}
	}
}

func normalizeResources(resources []Resource) []Resource {
	seen := make(map[Resource]struct{}, len(resources))
	out := make([]Resource, 0, len(resources))
	for _, resource := range resources {
		if resource == "" {
			continue
		}
		if _, ok := seen[resource]; ok {
			continue
		}
		seen[resource] = struct{}{}
		out = append(out, resource)
	}
	return out
}
