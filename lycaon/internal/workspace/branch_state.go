package workspace

import (
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
)

// BranchAvailability distinguishes a known loss of the tree from a failure
// to establish what the recorded branch holds.
type BranchAvailability uint8

const (
	BranchUnknown BranchAvailability = iota
	BranchAbsent
	BranchEvicted
	BranchLost
	BranchPresent
)

// BranchState takes the origin and layout from the same record. A live
// claim can require recovery even when that record is complete.
type BranchState struct {
	claim.WorkspaceStateSnapshot
	Availability BranchAvailability
	Chain        []string
	layout       SandboxLayout
}

// BranchWorkspaceState reads the durable record even when the tree is gone.
// Only a readable record can establish an eviction or a lost view.
func BranchWorkspaceState(root string) (BranchState, error) {
	root, err := cleanBranchRoot(root)
	if err != nil {
		return BranchState{}, err
	}
	info, err := os.Lstat(root)
	present := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return BranchState{}, err
	}
	if present && !info.IsDir() {
		return BranchState{}, fmt.Errorf("worker branch root is not a directory")
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
	if errors.Is(err, os.ErrNotExist) {
		if present {
			return BranchState{Availability: BranchUnknown}, nil
		}
		return BranchState{Availability: BranchAbsent}, nil
	}
	if err != nil {
		return BranchState{}, err
	}
	state := BranchState{Chain: meta.ParentCheckpointIDs}
	if rec, ok := liveClaim(root); ok {
		state.WorkspaceStateSnapshot = rec.state
	} else {
		state.WorkspaceStateSnapshot = snapshotFromJobMeta(root, meta)
	}
	// A released mount can leave its directory behind. A still-mounted
	// view or a failed inspection cannot be counted as an eviction.
	if present && !meta.SnapshotComplete {
		if err := RefuseMountedBranch(root); err != nil {
			return BranchState{}, err
		}
	}
	if !present || !meta.SnapshotComplete {
		state.Availability = BranchEvicted
		if meta.LastPublishedCheckpointID == "" {
			state.Availability = BranchLost
		}
	} else {
		state.layout, err = layoutFromJobMeta(meta)
		if err != nil {
			return BranchState{}, err
		}
		if err := validateBranchDirectories(root, state.layout); err != nil {
			return BranchState{}, err
		}
		state.Availability = BranchPresent
	}
	return state, nil
}

// NeedsRecovery also holds an unrecognized claim state.
func (b BranchState) NeedsRecovery() bool {
	return b.Availability == BranchUnknown || b.Availability == BranchAbsent || b.Readiness != claim.StateReady
}
