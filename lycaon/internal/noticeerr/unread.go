package noticeerr

// UnreadError reports a fact that could not be read. What the fact decides is
// held, neither allowed nor failed.
type UnreadError struct {
	Fact  string
	Cause error
}

func (e *UnreadError) Error() string { return "read " + e.Fact + ": " + e.Cause.Error() }
func (e *UnreadError) Unwrap() error { return e.Cause }
