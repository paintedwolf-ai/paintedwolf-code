package fspath

import "time"

// FileObservation binds content facts to native identity, change metadata, and size.
type FileObservation struct {
	Identity AllocationIdentity
	Changed  int64
	Size     int64
	Links    uint64
	Known    bool
}

// SettledBy reports that a change after now gives the file another observation. A
// file system tells two changes apart only when its clock ticked between them.
func (o FileObservation) SettledBy(now time.Time) bool {
	tick := 20 * time.Millisecond
	if o.Changed%int64(time.Second) == 0 {
		// It may record whole seconds only, or every second one.
		tick = 2 * time.Second
	}
	return o.Known && now.UnixNano()-o.Changed > tick.Nanoseconds()
}
