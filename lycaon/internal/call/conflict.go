package call

// Conflict is another worker's claim on a path that a worker asked for or wrote.
type Conflict struct {
	// Held says that the other worker holds the path. Otherwise it has changed it.
	Held bool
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
	case c.Nested != "":
		return "overlap_nested"
	default:
		return "overlap_reserved"
	}
}
