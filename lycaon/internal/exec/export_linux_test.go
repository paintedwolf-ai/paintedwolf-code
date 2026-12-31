//go:build linux

package exec

import "testing"

// TrackProcessGroup records a started process group the engine owns, by its
// leader's pid, so the group cannot outlive the engine. The returned func
// forgets it once the caller has torn the group down.
func TrackProcessGroup(leader int) (untrack func()) { return trackPID(reaperGroup, leader) }

// endByMark has no case: only the macOS sandbox marks a launch.
func endByMark(t *testing.T, _ answer) (int, error) {
	t.Skip("only the macOS sandbox marks a launch")
	return 0, nil
}
