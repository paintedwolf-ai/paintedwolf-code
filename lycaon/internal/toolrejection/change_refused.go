package toolrejection

// ChangeRefused marks the answer that a prepared file change may not be made.
// Nothing was written. It is final for that change, unlike a failure to write.
type ChangeRefused struct{ Err error }

func (e *ChangeRefused) Error() string { return e.Err.Error() }
func (e *ChangeRefused) Unwrap() error { return e.Err }
