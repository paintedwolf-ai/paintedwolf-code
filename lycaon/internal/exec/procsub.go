package exec

import "io"

// ProcessSubstitutionStream is an active <(list) or >(list) byte stream to be
// materialized as a named pipe (FIFO) for a confined external stage.
type ProcessSubstitutionStream struct {
	Reader io.ReadCloser
	Writer interface {
		io.Writer
		CloseWithError(error) error
	}
}
