package sourcesnapshot

import (
	"context"
	"errors"
	"io/fs"
	"syscall"

	"github.com/lycaon/lycaon/internal/sandbox"
)

// TreeError reports a project file, folder or rule file that could not be read.
// Every other failure of a capture is one of the host's own stores.
// It establishes neither that the path exists nor that it is gone.
type TreeError struct {
	Path  string
	Cause error
}

func (e *TreeError) Error() string { return "read " + e.Path + ": " + e.Cause.Error() }
func (e *TreeError) Unwrap() error { return e.Cause }

// Boundary leaves rel out of an observation, so its absence proves no deletion.
func (e *TreeError) Boundary(rootPath, rel string) Boundary {
	return Boundary{RootPath: rootPath, Path: rel, Reason: sandbox.BoundaryUnreadable, Detail: e.Cause.Error()}
}

// Gone reports that a read proved the path absent. No other failure does.
func Gone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func treeError(path string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &TreeError{Path: path, Cause: err}
}
