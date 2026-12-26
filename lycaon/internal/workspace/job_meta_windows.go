//go:build windows

package workspace

import (
	"os"

	"github.com/lycaon/lycaon/internal/enginepaths"
)

// Windows has no external placements or parent identity fence.
func writeHeldMeta(dir *os.Root, meta JobMeta) error {
	if enginepaths.WorkerPlacementFolderOf(dir.Name()) != "" {
		return ErrBranchVolumeUnavailable
	}
	return WriteJobMeta(dir.Name(), meta)
}
