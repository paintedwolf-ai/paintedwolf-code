//go:build darwin || linux

package fseffect

import (
	"sync"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fssync"
)

func syncFolderNow(fd int) (bool, error) { return fsyncFD(fd) }

func flushText(fd int) error { return fssync.FD(fd) }

// unchangedSince reports whether the file is still as it was when it was stable.
func unchangedSince(fd int, stable *unix.Stat_t) bool {
	var now unix.Stat_t
	return stable != nil && unix.Fstat(fd, &now) == nil && now.Ctim == stable.Ctim &&
		now.Mtim == stable.Mtim && now.Size == stable.Size && now.Mode == stable.Mode
}

// folderBatch holds one folder of each drive whose names were handed over. The
// descriptors belong to replacements that stay open until the batch is flushed.
type folderBatch struct {
	mu     sync.Mutex
	drives map[uint64]int
}

func (b *folderBatch) handOver(fd int) (bool, error) {
	var info unix.Stat_t
	if err := unix.Fstat(fd, &info); err != nil {
		return false, err
	}
	if _, err := syncFolderFD(fd, fssync.DriveFD); err != nil {
		return false, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.drives == nil {
		b.drives = map[uint64]int{}
	}
	b.drives[deviceID(&info)] = fd
	return false, nil
}

func (b *folderBatch) flush() error {
	for _, fd := range b.drives {
		if err := syncParentFD(fd); err != nil {
			return err
		}
	}
	return nil
}
