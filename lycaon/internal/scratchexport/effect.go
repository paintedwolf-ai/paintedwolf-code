package scratchexport

import "github.com/lycaon/lycaon/internal/scratch"

// DestinationEffect carries the normalized destination write effect for
// approval preview, grant identity, batch conflict keys, and audit logs.
// save_as is never a grant-neutral field.
type DestinationEffect = scratch.DestinationEffect

// BuildDestinationEffect normalizes rawDest and derives the consistent preview,
// approval/grant identity, batch conflict key, and audit fields for one save_as
// destination write effect using the shared scratch destination contract.
func BuildDestinationEffect(toolName, rawDest string) (DestinationEffect, error) {
	return scratch.BuildDestinationEffect(toolName, rawDest)
}
