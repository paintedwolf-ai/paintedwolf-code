package jobstate

import "time"

// LeaseHeld reports whether a running job's claim still has a live writer. A
// claim writes its lease in the same statement, so a job without one has none.
func LeaseHeld(until *time.Time, now time.Time) bool {
	return until != nil && now.Before(*until)
}
