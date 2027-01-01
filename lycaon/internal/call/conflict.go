package call

// Conflict is another worker's claim on a path that a worker asked for or wrote.
type Conflict struct {
	// Held says that the other worker holds the path. Otherwise it has changed it.
	Held bool
	// Unreserved says that a third worker holds the path that was changed, so
	// it is not reserved for the worker that wrote it.
	Unreserved bool
	// Nested is the claimed path when that is not the worker's own path but a
	// folder above it or something below it.
	Nested string
}

// Outcome names the conflict as path_reservations declares its notices.
func (c Conflict) Outcome() string {
	switch {
	case c.Held && c.Nested != "":
		return "blocked_nested"
	case c.Held:
		return "blocked"
	case c.Unreserved && c.Nested != "":
		return "changed_nested"
	case c.Unreserved:
		return "changed"
	case c.Nested != "":
		return "overlap_nested"
	default:
		return "overlap_reserved"
	}
}
