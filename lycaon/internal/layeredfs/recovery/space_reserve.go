package recovery

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
)

const (
	spaceReserveName = "space-reserve"
	// spaceReserveBytes covers the directories and records of one retention many times over.
	spaceReserveBytes = 1 << 20
)

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// HoldSpaceReserve sets room aside while there is some, and reports whether it is set aside. A worker
// that fills the volume leaves no block for even the record of its own retention, and without one its
// cancel can never finish.
func (c *Coordinator) HoldSpaceReserve() bool {
	if _, err := os.Lstat(filepath.Join(c.cfg.RootDir, spaceReserveName)); err == nil {
		return true
	}
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: c.cfg.RootDir, Rel: spaceReserveName},
		Source:   io.LimitReader(zeroReader{}, spaceReserveBytes),
		Mode:     0o600,
	})
	if err != nil {
		slog.Warn("worker recovery has no space reserve", "error", err)
	}
	return err == nil
}

// ReleaseSpaceReserve reports whether it freed anything. HoldSpaceReserve sets it aside again.
func (c *Coordinator) ReleaseSpaceReserve() bool {
	return os.Remove(filepath.Join(c.cfg.RootDir, spaceReserveName)) == nil
}

// HasSpaceReserve reports whether cancellation still has its dedicated space.
// Once it has been released, optional work must leave that room for the job record.
func (c *Coordinator) HasSpaceReserve() bool {
	info, err := os.Lstat(filepath.Join(c.cfg.RootDir, spaceReserveName))
	return err == nil && info.Mode().IsRegular() && info.Size() == spaceReserveBytes
}
