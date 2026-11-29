package inference

// LiveMemory estimates physical memory available for a new load on a unified system.
type LiveMemory struct {
	AvailableBytes uint64
	UnderPressure  bool
}
