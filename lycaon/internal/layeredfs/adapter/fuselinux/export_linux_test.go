//go:build linux

package fuselinux

// ThreadGroupDyingForTest exposes the dead-server proof over a fabricated proc directory.
func ThreadGroupDyingForTest(procDir string) bool { return threadGroupDying(procDir) }

// MountedForTest reports whether the mount table has an entry at path.
func MountedForTest(path string) (bool, error) { return anyMountPathActive([]string{path}) }
