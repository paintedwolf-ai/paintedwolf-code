//go:build !windows

package hostos

// NamedPipeAvailable reports that this platform has no named pipes.
func (Host) NamedPipeAvailable(string) (bool, error) { return false, nil }
