package watch

import (
	"fmt"
	"strings"
)

// RunTrigger is what started a standing watch run. Persisted run keys lead
// with it; standingRunKey writes that grammar and runTriggerOf reads it, and
// nothing else parses a run key.
type RunTrigger string

const (
	// RunTriggerManual is a person's run-now request; the key ends in the run ID.
	RunTriggerManual RunTrigger = "manual"
	// RunTriggerTimer is a scheduled occurrence; the key ends in the watch ID
	// and the occurrence instant.
	RunTriggerTimer RunTrigger = "timer"
	// RunTriggerChange is an observed change; the key ends in the watch ID and
	// the occurrence ID.
	RunTriggerChange RunTrigger = "change"
)

// allRunTriggers lists every trigger a run key may lead with.
func allRunTriggers() []RunTrigger {
	return []RunTrigger{RunTriggerManual, RunTriggerTimer, RunTriggerChange}
}

const runKeySeparator = ":"

// standingRunKey formats the unique run key for one trigger occurrence.
func standingRunKey(trigger RunTrigger, parts ...string) string {
	return strings.Join(append([]string{string(trigger)}, parts...), runKeySeparator)
}

// runKeyLikePattern matches every stored run key of one trigger in SQL LIKE.
func runKeyLikePattern(trigger RunTrigger) string {
	return string(trigger) + runKeySeparator + "%"
}

// runTriggerOf reads the trigger a stored run key leads with and refuses a key
// that leads with none.
func runTriggerOf(key string) (RunTrigger, error) {
	head, _, ok := strings.Cut(key, runKeySeparator)
	if ok {
		for _, trigger := range allRunTriggers() {
			if head == string(trigger) {
				return trigger, nil
			}
		}
	}
	return "", fmt.Errorf("watch run key %q names no run trigger", key)
}
