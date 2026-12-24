package testutil

// SetTo makes a settings store hold exactly value for the scope it updates.
func SetTo[T any](value T) func(*T) error {
	return func(stored *T) error {
		*stored = value
		return nil
	}
}
