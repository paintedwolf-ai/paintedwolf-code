package descriptors

import "log/slog"

// SpillSnapshot tracks the physical catalog high-water mark (including reusable
// extents) and additional reserved workspace. The catalog owns byte admission.
type SpillSnapshot struct {
	Allocated, Reserved, Reusable, Ceiling int64
	Pressure                               bool
}

func (c *Controller) ObserveCatalogBytes(allocated, reserved, reusable, ceiling int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := &c.state.Spill
	s.Allocated, s.Reserved, s.Reusable, s.Ceiling = allocated, reserved, reusable, ceiling
	if ceiling > 0 && (allocated+reserved)*100 >= ceiling*85 {
		c.enterSpillLocked()
	}
}
func (c *Controller) NoteCatalogSpaceDenied() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enterSpillLocked()
}
func (c *Controller) enterSpillLocked() {
	s := &c.state.Spill
	if !s.Pressure {
		slog.Warn("catalog storage under pressure", "allocated_bytes", s.Allocated, "reserved_bytes", s.Reserved, "capacity_bytes", s.Ceiling)
	}
	s.Pressure = true
	c.spillHealthy = 0
}
func (c *Controller) sampleSpillLocked() {
	s := &c.state.Spill
	if !s.Pressure {
		return
	}
	if s.Ceiling > 0 && (s.Allocated+s.Reserved)*100 < s.Ceiling*70 {
		c.spillHealthy++
		if c.spillHealthy >= 2 {
			s.Pressure = false
		}
	} else {
		c.spillHealthy = 0
	}
}
