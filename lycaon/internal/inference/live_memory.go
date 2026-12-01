package inference

// MemoryPressure is the severity reported by the operating system.
type MemoryPressure uint8

const (
	PressureNormal MemoryPressure = iota
	PressureWarning
	PressureCritical
)

// LiveMemory estimates physical memory available for a new load on a unified system.
type LiveMemory struct {
	AvailableBytes uint64
	Pressure       MemoryPressure
}
