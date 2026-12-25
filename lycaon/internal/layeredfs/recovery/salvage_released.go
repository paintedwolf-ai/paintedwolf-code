package recovery

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
)

// PreserveReleasedCheckpoint keeps the files of a worker's last checkpoint in the recovery folder if
// nothing names that checkpoint once ReleaseWorkerResult has run. It copies them, because another
// checkpoint can share the content.
func (c *Coordinator) PreserveReleasedCheckpoint(ctx context.Context, workerID, diag string) (*InterruptedWorkingRecord, error) {
	j, err := c.LoadWorkerJournal(workerID)
	if errors.Is(err, os.ErrNotExist) || (err == nil && j.LastPublishedCheckpointID == "") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	outlives, err := c.CheckpointOutlives(ctx, j.LastPublishedCheckpointID, workerID)
	if err != nil || outlives {
		return nil, err
	}
	store := c.cfg.CheckpointStore
	entries, err := checkpoint.ResultEntries(j.LastPublishedCheckpointID, j.ParentCheckpointIDs, func(id string) (checkpoint.Manifest, error) {
		manifest, err := store.LoadManifest(id)
		if errors.Is(err, checkpoint.ErrCheckpointNotFound) {
			// A checkpoint that is gone holds nothing that could be kept.
			return checkpoint.Manifest{}, nil
		}
		return manifest, err
	})
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		WorkerID: workerID, ViewID: j.ViewID, BaseCheckpointID: j.LastPublishedCheckpointID, InterruptedPhase: PhaseRelease, Diagnostic: diag,
	}, func() (salvagedWork, error) {
		work := salvagedWork{op: treeRemovalOp, paths: make([]layeredfs.QualifiedPath, 0, len(entries))}
		for path, entry := range entries {
			rel, err := changedFilePlace(path)
			if err != nil {
				return work, err
			}
			work.paths = append(work.paths, path)
			if entry.Deleted {
				continue
			}
			kept := salvagedEntry{rel: rel, info: checkpointedFile{name: filepath.Base(rel), entry: entry}}
			switch entry.Kind {
			case layeredfs.EntryRegular:
				kept.src = store.BlobPath(entry.Final.SHA256)
			case layeredfs.EntrySymlink:
				kept.link = entry.Final.LinkTarget
			default:
				continue
			}
			work.entries = append(work.entries, kept)
		}
		return work, nil
	})
}

// checkpointedFile describes a file as its checkpoint recorded it; the stored content has no mode or name.
type checkpointedFile struct {
	name  string
	entry checkpoint.ManifestEntry
}

func (f checkpointedFile) Name() string       { return f.name }
func (f checkpointedFile) Size() int64        { return f.entry.Final.Size }
func (f checkpointedFile) ModTime() time.Time { return f.entry.Final.ModTime }
func (f checkpointedFile) IsDir() bool        { return false }
func (f checkpointedFile) Sys() any           { return nil }

func (f checkpointedFile) Mode() fs.FileMode {
	if f.entry.Kind == layeredfs.EntrySymlink {
		return f.entry.Final.Mode.Perm() | fs.ModeSymlink
	}
	return f.entry.Final.Mode.Perm()
}
