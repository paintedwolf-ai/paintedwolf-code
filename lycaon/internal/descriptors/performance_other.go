//go:build !linux

package descriptors

// ClassifiedDescriptorCapture reports whether PerformanceSnapshot captures
// classified process descriptors and a separate admission sample.
const ClassifiedDescriptorCapture = false

// PerformanceSnapshot reports native handle accounting on platforms without Linux FD classes.
func (c *Controller) PerformanceSnapshot() (Snapshot, [fdClassCount]int, Snapshot) {
	state := c.Snapshot()
	return state, [fdClassCount]int{}, state
}
