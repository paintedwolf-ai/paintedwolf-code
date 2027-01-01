package watch

import (
	"container/heap"
	"sync"
	"time"
)

// Clock supplies wall-clock UTC time and a monotonic reading so tests can step
// wall and monotonic time independently (for example, suspended machine time).
type Clock interface {
	Now() time.Time
	Mono() time.Duration
}

var realClockOrigin = time.Now()

type RealClock struct{}

func (RealClock) Now() time.Time { return time.Now().UTC() }

func (RealClock) Mono() time.Duration { return time.Since(realClockOrigin) }

// DeadlineKind says what a deadline fires; AdvanceDue dispatches on it alone.
// Its order settles coinciding deadlines: handle expiry before timers, timers
// before standing schedule work, and wait timeouts last.
type DeadlineKind int

const (
	KindWatchExpiry DeadlineKind = iota + 1
	// KindWakeRetry retries an ambient wake; its ID is the session.
	KindWakeRetry
	// KindWatchTimer fires a watch's timer condition; its ID is the watch.
	KindWatchTimer
	// KindStandingTimer fires a standing watch's schedule; its ID is the watch.
	KindStandingTimer
	// KindStandingGap flushes a standing watch's held change; its ID is the watch.
	KindStandingGap
	// KindStandingRetry redispatches a project's standing runs; its ID is the project.
	KindStandingRetry
	// KindStandingSession reconciles a standing session's executions; its ID is the session.
	KindStandingSession
	// KindStandingOutcome retries recording a standing dispatch outcome; its ID is status:run_id.
	KindStandingOutcome
	// KindStandingRetention prunes completed standing watches; it has no ID.
	KindStandingRetention
	KindSamplerProbe
	KindProducerReplay
	KindWaitDeadline
	KindSubscriptionDue
	// KindSubscriptionDelivery retries deliveries the host did not take; its ID
	// is the subscription.
	KindSubscriptionDelivery
)

// DeadlineKey identifies one deadline: what it fires, and for which subject.
type DeadlineKey struct {
	Kind DeadlineKind
	ID   string
}

type DeadlineEntry struct {
	Key      DeadlineKey
	DueAt    time.Time
	seq      uint64
	index    int
	failures uint8
}

type deadlineSlice []*DeadlineEntry

func (h deadlineSlice) Len() int { return len(h) }

func (h deadlineSlice) Less(i, j int) bool {
	if !h[i].DueAt.Equal(h[j].DueAt) {
		return h[i].DueAt.Before(h[j].DueAt)
	}
	if h[i].Key.Kind != h[j].Key.Kind {
		return h[i].Key.Kind < h[j].Key.Kind
	}
	return h[i].seq < h[j].seq
}

func (h deadlineSlice) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}

func (h *deadlineSlice) Push(x any) {
	entry := x.(*DeadlineEntry)
	entry.index = len(*h)
	*h = append(*h, entry)
}

func (h *deadlineSlice) Pop() any {
	old := *h
	n := len(old)
	entry := old[n-1]
	old[n-1] = nil
	entry.index = -1
	*h = old[:n-1]
	return entry
}

// DeadlineHeap maintains all due times in a single min-heap of absolute instants.
type DeadlineHeap struct {
	mu      sync.Mutex
	items   deadlineSlice
	byKey   map[DeadlineKey]*DeadlineEntry
	nextSeq uint64
}

func NewDeadlineHeap() *DeadlineHeap {
	return &DeadlineHeap{byKey: make(map[DeadlineKey]*DeadlineEntry)}
}

func (d *DeadlineHeap) Upsert(kind DeadlineKind, id string, dueAt time.Time) {
	if (id == "") != (kind == KindStandingRetention) || dueAt.IsZero() {
		return
	}
	dueAt = dueAt.UTC()
	key := DeadlineKey{Kind: kind, ID: id}
	d.mu.Lock()
	defer d.mu.Unlock()
	if existing, ok := d.byKey[key]; ok {
		existing.DueAt = dueAt
		heap.Fix(&d.items, existing.index)
		return
	}
	d.insertLocked(&DeadlineEntry{Key: key, DueAt: dueAt})
}

// Different targets share one project dispatch deadline. Preserve the earliest retry.
func (d *DeadlineHeap) scheduleEarlier(entry DeadlineEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if current := d.byKey[entry.Key]; current == nil {
		d.insertLocked(&entry)
	} else if entry.DueAt.Before(current.DueAt) {
		current.DueAt = entry.DueAt
		heap.Fix(&d.items, current.index)
	}
}

// A concurrent edit may have installed a replacement while this item was in flight.
func (d *DeadlineHeap) scheduleIfAbsent(entry DeadlineEntry) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.byKey[entry.Key] == nil {
		d.insertLocked(&entry)
	}
}

func (d *DeadlineHeap) insertLocked(entry *DeadlineEntry) {
	d.nextSeq++
	entry.seq = d.nextSeq
	d.byKey[entry.Key] = entry
	heap.Push(&d.items, entry)
}

func (d *DeadlineHeap) Remove(kind DeadlineKind, id string) {
	key := DeadlineKey{Kind: kind, ID: id}
	d.mu.Lock()
	defer d.mu.Unlock()
	existing, ok := d.byKey[key]
	if !ok {
		return
	}
	delete(d.byKey, key)
	heap.Remove(&d.items, existing.index)
}

func (d *DeadlineHeap) Reset() {
	d.mu.Lock()
	d.items = nil
	d.byKey = make(map[DeadlineKey]*DeadlineEntry)
	d.nextSeq = 0
	d.mu.Unlock()
}

func (d *DeadlineHeap) Len() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.items)
}

func (d *DeadlineHeap) Peek() (DeadlineEntry, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.items) == 0 {
		return DeadlineEntry{}, false
	}
	return *d.items[0], true
}

const deadlinePassLimit = 64

// PopDue returns the oldest due page in priority order.
func (d *DeadlineHeap) PopDue(now time.Time) []DeadlineEntry {
	now = now.UTC()
	d.mu.Lock()
	defer d.mu.Unlock()
	var due []DeadlineEntry
	for len(due) < deadlinePassLimit && len(d.items) > 0 && !d.items[0].DueAt.After(now) {
		entry := heap.Pop(&d.items).(*DeadlineEntry)
		delete(d.byKey, entry.Key)
		due = append(due, *entry)
	}
	return due
}
