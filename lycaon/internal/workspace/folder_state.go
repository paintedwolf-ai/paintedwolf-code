package workspace

import (
	"context"
	"errors"
	"path/filepath"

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

// RequiresCopyBase distinguishes a selected copy from a legacy workspace
// whose comparison base is stored separately.
func (m JobMeta) RequiresCopyBase() bool {
	return m.folderState() == folderMaterialized && m.SelectionReason != ""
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

// CheckFolder verifies the volume and accounts for earlier writers.
// A folder may change hands only after discovery accounts for every
// connection at that address, even one not attributed to the worker.
func (m *Manager) CheckFolder(ctx context.Context, root string) error {
	if err := BranchVolumeAvailable(m.stateRoot, root); err != nil {
		return err
	}
	c := &m.connections
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed {
		if _, err := m.recoverWorkerViews(ctx); err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
	}
	if c.index == nil {
		idx, err := scanConnections(m.branchRoot)
		if err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
		return idx.held(root)
	}
	return c.check(ctx, m, filepath.Clean(root))
}

func (c *startupConnections) check(ctx context.Context, m *Manager, root string) error {
	if c.index.offline[root] != nil {
		if err := c.resume(ctx, m, root); err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
	}
	found, pending := c.pending[root]
	if !pending && c.index.held(root) == nil {
		return nil
	}
	coord := m.recoveryCoordinator() //nolint:contextcheck // Private Git opens once for the engine.
	if coord == nil {
		return errNoRecoveryCoordinator
	}
	c.index.settle(ctx, coord, root)
	if err := c.index.held(root); err != nil {
		return err
	}
	if pending {
		report := c.recoverFolder(ctx, m.stateRoot, coord, found)
		if !report.Deletable() {
			return &recovery.RuntimeBlockedError{Report: report}
		}
	}
	return nil
}
