//go:build !linux

package nixgeneration

// runningLayout reports no generation: release packages install as Nix
// generations only on Linux.
func runningLayout() (*Layout, error) { return nil, nil }
