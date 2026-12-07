//go:build !linux

package descriptors

// PerformanceSnapshot reports native handle accounting on platforms without Linux FD classes.
func (c *Controller) PerformanceSnapshot() (Snapshot, [fdClassCount]int) {
	return c.Snapshot(), [fdClassCount]int{}
}
