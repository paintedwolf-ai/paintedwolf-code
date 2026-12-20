package osprocess

// ProcessState is the kernel scheduling state observed for one verified incarnation.
type ProcessState uint8

const (
	StateUnknown ProcessState = iota
	StateRunning
	StateStopped
	StateExited
)
