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
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	last := j.LastPublishedCheckpointID
	if last == "" {
		return nil, nil
	}
	if outlives, err := c.CheckpointOutlives(ctx, last); err == nil && outlives {
		return nil, nil
	}
	store := c.cfg.CheckpointStore
	entries, err := checkpoint.ResultEntries(last, j.ParentCheckpointIDs, store.LoadManifest)
	if err != nil {
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	return preserveInQuarantine(c, InterruptedWorkingRecord{
		FormatVersion: FormatVersion, WorkerID: workerID, RoundID: j.ActiveRoundID, ViewID: j.ViewID, BaseCheckpointID: last, InterruptedPhase: PhaseRelease, Diagnostic: diag,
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

// CheckpointOutlives answers whether the checkpoint will still be held
// after all workers, including any stacked children, give up their results.
func (c *Coordinator) CheckpointOutlives(ctx context.Context, id string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	claims, err := c.ListClaims()
	if err != nil {
		return false, err
	}
	var lasting []string
	for _, claim := range claims {
		if claim.Kind.OutlivesWorkers() {
			lasting = append(lasting, claim.CheckpointIDs...)
		}
	}
	refs := &references{checkpoints: make(map[string]bool), blobs: make(map[string]bool)}
	if err := expandCheckpointReferences(c, refs, lasting); err != nil {
		return false, err
	}
	return refs.checkpoints[id], nil
}
