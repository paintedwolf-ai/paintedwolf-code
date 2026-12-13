package cost

// normalizeCaller defaults an untagged event to the coordinator bucket.
func normalizeCaller(caller string) string {
	if caller == "" {
		return CallerCoordinator
	}
	return caller
}
