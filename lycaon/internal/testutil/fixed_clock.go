package testutil

import (
	"sync"
	"time"
)

// FixedClock provides a controllable deterministic clock for test fixtures.
type FixedClock struct {
	mu        sync.Mutex
	wall      time.Time
	monotonic int64
}

// NewFixedClock returns a FixedClock initialized to wall.
func NewFixedClock(wall time.Time) *FixedClock {
	return &FixedClock{wall: wall.UTC()}
}

func (c *FixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.wall
}

func (c *FixedClock) MonotonicNanos() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.monotonic
}

func (c *FixedClock) WallResolutionNanos() int64      { return 1 }
func (c *FixedClock) MonotonicResolutionNanos() int64 { return 1 }

// Advance moves both wall and monotonic clocks forward by d.
func (c *FixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.wall = c.wall.Add(d)
	c.monotonic += d.Nanoseconds()
	c.mu.Unlock()
}
