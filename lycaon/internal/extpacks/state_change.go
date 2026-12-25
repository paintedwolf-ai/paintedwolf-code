package extpacks

// StateWrite is one state file an operation replaces.
type StateWrite struct {
	Path           string
	Previous, Next []byte
}

// StateChange compares one state file with what an operation read and wrote.
type StateChange struct {
	Previous string
	Next     string
	Current  string
}

// NewStateChange identifies each content by its SHA-256 hash; nil and empty
// bytes hash identically.
func NewStateChange(previous, next, current []byte) StateChange {
	return StateChange{Previous: contentHash(previous), Next: contentHash(next), Current: contentHash(current)}
}

// StatePublished reports whether an operation got past its last write. The
// desired file is written after the lock, so once it no longer holds its
// previous content the operation is complete or the file was edited since;
// neither is undone.
func StatePublished(desired, lock StateChange) bool {
	if desired.Previous != desired.Next {
		return desired.Current != desired.Previous
	}
	return lock.Previous == lock.Next || lock.Current != lock.Previous
}
