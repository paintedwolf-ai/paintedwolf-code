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
	if errors.Is(classifyProvisionError(err), ErrWorkspaceStorageExhausted) ||
		errors.Is(err, ErrInvalidLayout) ||
		errors.Is(err, workerplacement.ErrNoLocationOutsideRoots) || errors.Is(err, workerplacement.ErrInsideAttachedRoot) ||
		recovery.CheckpointUnusable(err) {
		return true
	}
	// An adapter that names a cause reports what failed, not what it refuses.
	var refused *adapter.AdapterError
	return errors.As(err, &refused) && refused.Cause == nil &&
		(adapter.IsLastingMountReason(refused.ReasonCode) ||
			refused.ReasonCode == adapter.ReasonInvalidSelection || refused.ReasonCode == adapter.ReasonUnauthorizedRoot)
}
