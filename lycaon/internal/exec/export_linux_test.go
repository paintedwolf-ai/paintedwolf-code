//go:build linux

package exec

// TrackProcessGroup records a started process group the engine owns, by its
// leader's pid, so the group cannot outlive the engine. The returned func
// forgets it once the caller has torn the group down.
func TrackProcessGroup(leader int) (untrack func()) { return trackPID(reaperGroup, leader) }
