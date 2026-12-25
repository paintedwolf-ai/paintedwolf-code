//go:build !darwin && !linux

package layeredfs

// KnownNameFolding knows nothing where the platform offers no answer.
func KnownNameFolding(string) (NameFolding, bool) { return NameFolding{}, false }
