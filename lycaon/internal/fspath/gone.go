package fspath

import (
	"errors"
	"io/fs"
	"syscall"
)

// Gone reports that a read proved the path absent. No other failure does.
func Gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// UnreadError reports a path that could not be read. It establishes neither
// that the path exists nor that it is gone.
type UnreadError struct {
	Path  string
	Cause error
}

func (e *UnreadError) Error() string { return "read " + e.Path + ": " + e.Cause.Error() }
func (e *UnreadError) Unwrap() error { return e.Cause }
