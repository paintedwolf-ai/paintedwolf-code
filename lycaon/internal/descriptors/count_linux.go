package descriptors

// ClassifiedDescriptorCapture reports whether PerformanceSnapshot captures
// classified process descriptors and a separate admission sample.
const ClassifiedDescriptorCapture = true

func countNativeFDs() (map[uintptr]struct{}, bool) { return countDirectory("/proc/self/fd", nil) }

// PerformanceSnapshot takes a fresh classified census for an enabled capture.
// Admission keeps its cached, count-only sample.
func (c *Controller) PerformanceSnapshot() (Snapshot, [fdClassCount]int, Snapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshLocked()
	state := c.state
	var classes [fdClassCount]int
	ids, ok := countDirectory("/proc/self/fd", &classes)
	state.SampleTime = c.now()
	state.Sampled = ok
	state.Measured = len(ids)
	state.Identified = c.identified(ids)
	state.Unmanaged = max(0, state.Measured-state.Identified)
	return state, classes, c.state
}
