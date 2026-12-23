package repochange

import (
	"os"

	"github.com/lycaon/lycaon/internal/fspath"
)

// watchOpening is the instant before a watch's stream started. macOS can report
// an earlier change seconds into the watch. The resync that opens every watch
// already covers it, so such a report is not a new change.
type watchOpening struct {
	floor  fspath.ChangeFloor
	device uint64
}

func openingAt(root string) watchOpening {
	folder, err := os.Open(root)
	if err != nil {
		return watchOpening{}
	}
	defer func() { _ = folder.Close() }()
	floor := fspath.FolderChangeFloor(folder)
	info, err := folder.Stat()
	if err != nil {
		return watchOpening{}
	}
	return watchOpening{floor: floor, device: fspath.ObserveFile(info).Identity.Device}
}

// covers reports whether the entry at path is as it was at the opening. The
// floor holds for the root's volume only. A missing entry may have been removed
// since.
func (o watchOpening) covers(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	seen := fspath.ObserveFile(info)
	return seen.Identity.Device == o.device && o.floor.Settles(seen)
}
