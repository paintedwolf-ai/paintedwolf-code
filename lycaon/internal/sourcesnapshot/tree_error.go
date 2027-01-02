package sourcesnapshot

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sandbox"
)

// treeError marks a failed read of a project file, folder or rule file. Every
// other failure of a capture is one of the host's own stores.
func treeError(path string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return &fspath.UnreadError{Path: path, Cause: err}
}

// UnreadBoundary leaves rel out of an observation, so its absence proves no deletion.
func UnreadBoundary(rootPath, rel string, cause error) Boundary {
	return Boundary{RootPath: rootPath, Path: rel, Reason: sandbox.BoundaryUnreadable, Detail: fspath.UnreadReason(cause)}
}
