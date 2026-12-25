package workspace

import (
	"errors"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workerplacement"
)

// ErrInvalidLayout refuses project roots no workspace can be made of.
var ErrInvalidLayout = errors.New("workspace layout is invalid")

// PreparationRefused reports that a workspace cannot be made, by any later attempt either. The
// error says so itself: a failed read, a lock that was not free or a caller that gave up does not.
func PreparationRefused(err error) bool {
	return errors.Is(classifyProvisionError(err), ErrWorkspaceStorageExhausted) ||
		errors.Is(err, ErrInvalidLayout) || errors.Is(err, adapter.ErrRefused) ||
		errors.Is(err, workerplacement.ErrNoLocationOutsideRoots) || errors.Is(err, workerplacement.ErrInsideAttachedRoot) ||
		recovery.CheckpointUnusable(err)
}
