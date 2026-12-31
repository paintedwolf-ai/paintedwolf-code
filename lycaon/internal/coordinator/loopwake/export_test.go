package loopwake

import (
	"maps"
	"slices"
)

// WaitTriggers lists everything a wait can be on: each condition that can be
// subscribed to, and a parked command's end.
func WaitTriggers() []WaitTrigger {
	return append(slices.Sorted(maps.Keys(validWaitTriggers)), WaitTriggerProgramDone)
}
