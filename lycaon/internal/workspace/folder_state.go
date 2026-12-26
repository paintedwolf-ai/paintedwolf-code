package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

type folderState uint8

const (
	folderUnknown folderState = iota
	folderUnfinished
	folderMaterialized
	folderMounted
	folderSettled
	folderCleared
)

// A skeleton has no kind until preparation finishes. Settlement proves
// the runtime is gone, never that the folder contains a complete copy.
func (m JobMeta) folderState() folderState {
	if m.FormatVersion != JobMetaFormatV1 && m.FormatVersion != JobMetaFormatV2 {
		return folderUnknown
	}
	if p := m.Release; p != nil {
		if p.Identity == "" || p.Digest == "" || m.Preparing != "" {
			return folderUnknown
		}
		if p.Evicted {
			if m.SnapshotComplete {
				return folderUnknown
			}
			return folderCleared
		}
	}
	if !m.SnapshotComplete {
		if m.Settled || m.Release != nil {
			return folderSettled
		}
		return folderUnfinished
	}
	if m.Settled || m.Preparing != "" {
		return folderUnknown
	}
	switch m.PreparationKind {
	case adapter.PreparationMounted:
		return folderMounted
	case adapter.PreparationMaterialized:
		return folderMaterialized
	case "":
		if m.FormatVersion == JobMetaFormatV1 {
			return folderMaterialized
		}
	}
	return folderUnknown
}

func (s folderState) finished() bool {
	return s == folderMaterialized || s == folderMounted
}

func (m *JobMeta) finishSnapshot() {
	m.SnapshotComplete, m.Settled, m.Preparing = true, false, ""
}

func (m *JobMeta) markSettled() {
	m.SnapshotComplete, m.Settled = false, true
}

// A folder may change hands only after discovery accounts for every
// connection at that address, even one not attributed to the worker.
func (m *Manager) checkFolder(ctx context.Context, root string) error {
	c := &m.connections
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed {
		if _, err := m.recoverWorkerViews(ctx); err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
	}
	if c.index == nil {
		idx, err := scanConnections(filepath.Join(m.branchRoot, adapterRuntimeDirName))
		if err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
		return idx.held(root)
	}
	root = filepath.Clean(root)
	tree, pending := c.pending[root]
	if !pending && c.index.held(root) == nil {
		return nil
	}
	coord := m.recoveryCoordinator()
	if coord == nil {
		return errNoRecoveryCoordinator
	}
	c.index.settle(ctx, coord, root)
	if err := c.index.held(root); err != nil {
		return err
	}
	if pending {
		meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(root))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if meta.folderState() == folderUnfinished {
			report := coord.RecoverWorkerRuntime(ctx, tree.JobID)
			if !report.Deletable() {
				return &recovery.RuntimeBlockedError{Report: report}
			}
			if err := markBranchNeedsRebuild(root); err != nil {
				return err
			}
		}
		delete(c.pending, root)
	}
	return nil
}
