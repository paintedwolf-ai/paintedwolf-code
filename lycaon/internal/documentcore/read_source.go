package documentcore

// ReadSource identifies the exact captured byte representation being delivered.
type ReadSource struct {
	ID, SHA256, Representation string
	Bytes                      int64
}
