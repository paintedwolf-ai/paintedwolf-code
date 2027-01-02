// Package descriptors admits concurrent engine operations before they open handles.
package descriptors

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

type Class uint8

const (
	Backing Class = iota
	Scan
	Watch
	Socket
	Control
	Critical
	Catalog
	Child
	Transient
	Outbound
	Primary
	classCount
)
const (
	PrimaryConnectionSlots = 8
	primaryFloor           = 2 * PrimaryConnectionSlots
	policyCeiling          = 8192
	margin                 = 16
	CriticalSlots          = 31
	criticalReserve        = 1 + CriticalSlots
	sampleInterval         = 5 * time.Second
	maxWaiters             = 128
)

var caps = [classCount]int{Backing: 8, Scan: 512, Watch: 4096, Socket: 128, Control: 1, Critical: CriticalSlots, Catalog: 1024, Child: 1024, Transient: 1024, Outbound: 512, Primary: 1024}
var ErrCapacity = errors.New("engine capacity temporarily unavailable")

type Snapshot struct {
	Spill      SpillSnapshot
	Capacity   int
	NativeSoft uint64
	NativeHard uint64
	NearLimit  bool
	Measured   int
	Unmanaged  int
	Identified int
	Reserved   int
	ByClass    [classCount]int
	Sampled    bool
	SampleTime time.Time
	Pressure   bool
	Cause      Limit
}

type Controller struct {
	mu              sync.Mutex
	now             func() time.Time
	observe         func() Observation
	confirm         func() bool
	known           map[uintptr]*Lease
	state           Snapshot
	next            time.Time
	sampledReserved int
	clearSamples    int
	healthyHeadroom int
	spillHealthy    int
	changed         chan struct{}
	blocked         int
	waiters         int
}

var process = sync.OnceValue(func() *Controller { return newController(ObserveNative, time.Now) })

func Process() *Controller { return process() }

func newController(observe func() Observation, now func() time.Time) *Controller {
	return &Controller{observe: observe, now: now, confirm: confirmOpen, known: make(map[uintptr]*Lease)}
}

func (c *Controller) refreshLocked() {
	now := c.now()
	sinceSample := now.Sub(c.state.SampleTime)
	delta := c.state.Reserved - c.sampledReserved
	if now.Before(c.next) && (sinceSample < 250*time.Millisecond || (delta < 256 && delta > -256)) {
		return
	}
	c.next = now.Add(sampleInterval)
	c.sampleSpillLocked()
	observed := c.observe()
	s := &c.state
	s.Capacity = min(policyCeiling, observed.limit)
	s.NativeSoft = observed.nativeSoft
	s.NativeHard = observed.nativeHard
	c.sampledReserved = s.Reserved
	wasPressure := s.Pressure
	defer func() {
		if s.Pressure && !wasPressure && s.Sampled {
			slog.Warn("engine handle capacity under pressure", "measured", s.Measured, "reserved", s.Reserved, "policy_capacity", s.Capacity)
		}
	}()
	s.Sampled = observed.Available
	if !observed.Available {
		s.Pressure = true
		c.clearSamples = 0
		return
	}
	s.Measured = observed.Count
	if s.NativeSoft > 0 {
		occupied := uint64(max(0, s.Measured))
		if occupied+criticalReserve+margin >= s.NativeSoft {
			s.NearLimit = true
			c.healthyHeadroom = 0
		} else if occupied+criticalReserve+margin+16 < s.NativeSoft {
			c.healthyHeadroom++
			if c.healthyHeadroom >= 2 {
				s.NearLimit = false
			}
		} else {
			c.healthyHeadroom = 0
		}
	}

	s.Identified = c.identified(observed.ids)
	s.Unmanaged = max(0, s.Measured-s.Identified)
	s.SampleTime = now
	// The OS population includes inherited and opaque native handles. Counting
	// unidentified managed descriptors twice is conservative during attribution.
	use := s.Unmanaged + s.Reserved
	switch {
	case use*100 >= s.Capacity*85:
		s.Pressure = true
		c.clearSamples = 0
	case use*100 < s.Capacity*70:
		if s.Cause == SystemLimit && !c.confirm() {
			c.clearSamples = 0
			return
		}
		c.clearSamples++
		if c.clearSamples >= 2 {
			s.Pressure = false
			s.Cause = NoLimit
		}
	default:
		c.clearSamples = 0
	}
}

func (c *Controller) identified(ids map[uintptr]struct{}) int {
	count := 0
	for id := range c.known {
		if _, ok := ids[id]; ok {
			count++
		}
	}
	return count
}

func (c *Controller) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked()
	return c.state
}

type Lease struct {
	once   sync.Once
	owner  *Controller
	class  Class
	slots  int
	ids    []uintptr
	closed bool
}

func (c *Controller) reserveLocked(class Class, slots int) bool {
	// Large native watch allocations are opaque. The OS can retire their
	// underlying directory handles asynchronously after the stream closes.
	if class == Watch && slots >= margin {
		c.next = time.Time{}
	}
	c.refreshLocked()
	s := &c.state
	if class >= classCount || slots < 1 || s.ByClass[class]+slots > caps[class] {
		return false
	}
	// Keep ordinary room for the indexed/polled path when more roots
	// would otherwise retain the available budget in native watches.
	ordinary := s.Capacity - margin - criticalReserve - primaryFloor
	if class == Watch && s.ByClass[Watch]+slots > ordinary/2 {
		return false
	}
	protectedPrimary := class == Primary && s.ByClass[Primary]+slots <= primaryFloor
	if class != Critical && class != Control && !protectedPrimary {
		ordinaryUsed := s.Reserved - s.ByClass[Critical] - s.ByClass[Control] - min(primaryFloor, s.ByClass[Primary])
		if !s.Sampled || s.Pressure || s.Unmanaged+ordinaryUsed+slots > s.Capacity-margin-criticalReserve-primaryFloor {
			return false
		}
	} else if c.reserveUnavailableLocked() {
		return false
	}
	// The protected allowance is carved out before ordinary grants. At a real
	// externally caused shortage permit one bounded attempt: only the open can
	// settle whether short critical I/O remains possible.
	s.Reserved += slots
	s.ByClass[class] += slots
	return true
}

// reserveUnavailableLocked reports a process limit too low for the protected
// allowance. No release changes that.
func (c *Controller) reserveUnavailableLocked() bool {
	return c.state.Capacity > 0 && c.state.Capacity < criticalReserve+primaryFloor+margin
}

func (c *Controller) tryLocked(class Class, slots int) (*Lease, bool) {
	if !c.reserveLocked(class, slots) {
		return nil, false
	}
	return &Lease{owner: c, class: class, slots: slots}, true
}
func (c *Controller) returnLocked(class Class, n int) {
	// Native watch invalidation can return before the kernel retires its vnodes.
	// Reconcile that residual before any class can spend the released capacity.
	if class == Watch && n >= margin {
		c.next = time.Time{}
	}
	c.state.ByClass[class] -= n
	c.state.Reserved -= n
	if c.changed != nil {
		close(c.changed)
		c.changed = nil
	}
}

// waitLocked gives the notification the lifetime of the callers waiting for it.
// When timeout > 0, it also wakes after timeout so callers can re-sample OS state.
// It returns with the controller lock reacquired.
func (c *Controller) waitLocked(ctx context.Context, timeout time.Duration) {
	if c.changed == nil {
		c.changed = make(chan struct{})
	}
	changed := c.changed
	c.blocked++
	c.mu.Unlock()
	var timer *time.Timer
	var tick <-chan time.Time
	if timeout > 0 {
		timer = time.NewTimer(timeout)
		tick = timer.C
	}
	select {
	case <-ctx.Done():
	case <-changed:
	case <-tick:
	}
	if timer != nil {
		timer.Stop()
	}
	c.mu.Lock()
	c.blocked--
	if c.blocked == 0 {
		c.changed = nil
	}
}

// WaitUntilReturned blocks until every descriptor class is at or below baseline
// or ctx expires. It wakes on each lease release without polling.
func (c *Controller) WaitUntilReturned(ctx context.Context, baseline Snapshot) (Snapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for {
		if returnedToBaseline(c.state.ByClass, baseline.ByClass) {
			return c.state, nil
		}
		if err := ctx.Err(); err != nil {
			return c.state, err
		}
		c.waitLocked(ctx, 0)
	}
}

func returnedToBaseline(current, baseline [classCount]int) bool {
	for class, before := range baseline {
		if current[class] > before {
			return false
		}
	}
	return true
}

func (c *Controller) TryAcquire(class Class, slots int) (*Lease, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tryLocked(class, slots)
}

// Acquire waits for a release until ctx ends. Critical callers already hold
// finished work, so the bound on waiters does not refuse them.
func (c *Controller) Acquire(ctx context.Context, class Class, slots int) (*Lease, error) {
	if class >= classCount || slots < 1 || slots > caps[class] {
		return nil, ErrCapacity
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if class != Critical && c.waiters >= maxWaiters {
		return nil, ErrCapacity
	}
	c.waiters++
	defer func() { c.waiters-- }()
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if lease, ok := c.tryLocked(class, slots); ok {
			return lease, nil
		}
		if class == Critical && c.reserveUnavailableLocked() {
			return nil, ErrCapacity
		}
		c.waitLocked(ctx, sampleInterval)
	}
}

// RetainSlots returns the unused part of an untagged construction envelope.
func (l *Lease) RetainSlots(count int) {
	c := l.owner
	c.mu.Lock()
	defer c.mu.Unlock()
	if !l.closed && len(l.ids) == 0 && count >= 0 && count < l.slots {
		c.returnLocked(l.class, l.slots-count)
		l.slots = count
	}
}

func (l *Lease) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		c := l.owner
		c.mu.Lock()
		defer c.mu.Unlock()
		l.forgetLocked()
		l.closed = true
		c.returnLocked(l.class, l.slots)
	})
}
