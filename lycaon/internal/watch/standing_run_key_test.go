package watch

import "testing"

// Every run trigger survives a round trip through the one run-key formatter
// and parser, whatever the key's remaining parts hold, and a key that leads
// with no trigger is refused.
func TestStandingRunKeyRoundTrip(t *testing.T) {
	partSets := [][]string{{"run-1"}, {"watch-1", "2026-12-08T10:00:00Z"}, {"watch-1", "timer:0:x"}, {"manual:inner"}}
	for _, trigger := range allRunTriggers() {
		for _, parts := range partSets {
			key := standingRunKey(trigger, parts...)
			got, err := runTriggerOf(key)
			if err != nil || got != trigger {
				t.Fatalf("runTriggerOf(%q) = %q, %v; want %q", key, got, err, trigger)
			}
		}
	}
	for _, key := range []string{"", "manual", "unknown:run-1", ":run-1"} {
		if got, err := runTriggerOf(key); err == nil {
			t.Fatalf("runTriggerOf(%q) = %q; want refusal", key, got)
		}
	}
}
