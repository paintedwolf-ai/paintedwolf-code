//go:build !linux

package descriptors

// PerformanceSnapshot reports native handle accounting on platforms without Linux FD classes.
func (c *Controller) PerformanceSnapshot() (Snapshot, [fdClassCount]int, Snapshot) {
	state := c.Snapshot()
	return state, [fdClassCount]int{}, state
}
