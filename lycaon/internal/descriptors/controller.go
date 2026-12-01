// Package descriptors admits concurrent engine operations before they open handles.
package descriptors

import (
	"context"
	"errors"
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
	classCount
)
const (
	policyCeiling   = 8192
	margin          = 16
	CriticalSlots   = 31
	criticalReserve = 1 + CriticalSlots
	sampleInterval  = 5 * time.Second
	maxWaiters      = 128
)

var caps = [classCount]int{Backing: 8, Scan: 512, Watch: 4096, Socket: 128, Control: 1, Critical: CriticalSlots, Catalog: 1024, Child: 1024, Transient: 1024, Outbound: 512}
var ErrCapacity = errors.New("engine capacity temporarily unavailable")

type Snapshot struct {
	Capacity   int
	Measured   int
	Reserved   int
	ByClass    [classCount]int
	Sampled    bool
	SampleTime time.Time
	Pressure   bool
	Cause      Limit
}

type Controller struct {
	mu           sync.Mutex
	now          func() time.Time
	observe      func() (limit, count int, ok bool)
	state        Snapshot
	next         time.Time
	clearSamples int
	changed      chan struct{}
	waiters      int
}

var process = sync.OnceValue(func() *Controller { return newController(nativeSample, time.Now) })

func Process() *Controller { return process() }

func newController(observe func() (int, int, bool), now func() time.Time) *Controller {
	return &Controller{observe: observe, now: now, changed: make(chan struct{})}
}

func (c *Controller) refreshLocked() {
	now := c.now()
	if now.Before(c.next) {
		return
	}
	c.next = now.Add(sampleInterval)
	limit, n, ok := c.observe()
	s := &c.state
	s.Capacity = min(policyCeiling, limit)
	s.Sampled = ok
	if !ok {
		s.Pressure = true
		c.clearSamples = 0
		return
	}
	s.Measured = n
	s.SampleTime = now
	// The OS population includes inherited and opaque native handles. Counting
	// unidentified managed descriptors twice is conservative during attribution.
	use := s.Measured + s.Reserved
	switch {
	case use*100 >= s.Capacity*85:
		s.Pressure = true
		c.clearSamples = 0
	case use*100 < s.Capacity*70:
		c.clearSamples++
		if c.clearSamples >= 2 && s.Cause != SystemLimit {
			s.Pressure = false
			s.Cause = NoLimit
		}
	default:
		c.clearSamples = 0
	}
}

func (c *Controller) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked()
	return c.state
}

type Lease struct {
	once  sync.Once
	owner *Controller
	class Class
	slots int
}

func (c *Controller) tryLocked(class Class, slots int) (*Lease, bool) {
	c.refreshLocked()
	s := &c.state
	if class >= classCount || slots < 1 || s.ByClass[class]+slots > caps[class] || !s.Sampled {
		return nil, false
	}
	total := s.Capacity - margin
	usage := s.Measured + s.Reserved
	if class != Critical && class != Control {
		if s.Pressure {
			return nil, false
		}
		total -= criticalReserve
		usage -= s.ByClass[Critical] + s.ByClass[Control]
	}
	if usage+slots > total {
		return nil, false
	}
	s.Reserved += slots
	s.ByClass[class] += slots
	return &Lease{owner: c, class: class, slots: slots}, true
}

func (c *Controller) TryAcquire(class Class, slots int) (*Lease, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tryLocked(class, slots)
}

func (c *Controller) Acquire(ctx context.Context, class Class, slots int) (*Lease, error) {
	if class >= classCount || slots < 1 || slots > caps[class] {
		return nil, ErrCapacity
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.waiters >= maxWaiters {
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
		changed := c.changed
		c.mu.Unlock()
		timer := time.NewTimer(sampleInterval)
		select {
		case <-ctx.Done():
		case <-changed:
		case <-timer.C:
		}
		timer.Stop()
		c.mu.Lock()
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
		c.state.ByClass[l.class] -= l.slots
		c.state.Reserved -= l.slots
		close(c.changed)
		c.changed = make(chan struct{})
	})
}
