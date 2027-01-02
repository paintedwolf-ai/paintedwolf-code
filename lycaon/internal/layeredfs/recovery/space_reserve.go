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

// spaceReserve is the room in root that only finishing a cancel may use.
type spaceReserve struct{ root string }

// ensure sets room aside while there is some. A worker that fills the volume leaves
// no block for even the record of its own retention, and without one its cancel can never finish.
func (r spaceReserve) ensure() {
	if _, err := os.Lstat(filepath.Join(r.root, spaceReserveName)); err == nil {
		return
	}
	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: r.root, Rel: spaceReserveName},
		Source:   io.LimitReader(zeroReader{}, spaceReserveBytes),
		Mode:     0o600,
	})
	if err != nil {
		slog.Warn("worker recovery has no space reserve", "error", err)
	}
}

// ReleaseSpaceReserve reports whether it freed anything. The next engine start sets it aside again.
func (r spaceReserve) ReleaseSpaceReserve() bool {
	return os.Remove(filepath.Join(r.root, spaceReserveName)) == nil
}

// HasSpaceReserve reports whether cancellation still has its dedicated space.
// Once it has been released, optional work must leave that room for the job record.
func (r spaceReserve) HasSpaceReserve() bool {
	info, err := os.Lstat(filepath.Join(r.root, spaceReserveName))
	return err == nil && info.Mode().IsRegular() && info.Size() == spaceReserveBytes
}
