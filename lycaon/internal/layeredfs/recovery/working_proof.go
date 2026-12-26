package recovery

import (
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// Only the disconnected view can prove that no later mutation is being discarded.
type WorkingProof struct {
	dir        os.FileInfo
	checkpoint string
}

func inspectWorkingStorage(backing string, manifest checkpoint.Manifest) (*WorkingProof, error) {
	if backing == "" {
		// Materialized views have no separate working storage.
		return &WorkingProof{checkpoint: manifest.CheckpointID}, nil
	}
	info, err := os.Lstat(backing)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%w: invalid backing folder %s", ErrCorruptRecoveryMetadata, backing)
	}
	changes, err := layeredfs.ReadWorkingChanges(backing)
	if err != nil {
		return nil, err
	}
	delta, err := manifest.Differences(changes)
	if err != nil || len(delta) != 0 {
		return nil, err
	}
	return &WorkingProof{dir: info, checkpoint: manifest.CheckpointID}, nil
}
