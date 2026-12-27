//go:build windows

package workspace

import (
	"os"

	"github.com/lycaon/lycaon/internal/enginepaths"
)

// Windows has no external placements or parent identity fence.
func heldMetaIdentity(dir *os.Root) (string, error) {
	if enginepaths.WorkerPlacementFolderOf(dir.Name()) != "" {
		return "", ErrBranchVolumeUnavailable
	}
	return "", nil
}
