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
	if err := BranchVolumeAvailable(m.placement.stateRoot, root); err != nil {
		return err
	}
	return m.connections.check(ctx, m, filepath.Clean(root))
}

type folderCheck struct {
	done chan struct{}
	stop context.CancelFunc
	err  error
}

// CloseRecovery stops admission and drains the users of the recovery
// store before the engine releases its instance lock.
func (m *Manager) CloseRecovery() { closeRecovery(m) }

func closeRecovery(m *Manager) {
	c := &m.connections
	c.mu.Lock()
	c.closed = true
	var active []*folderCheck
	if c.loading != nil {
		active = append(active, &c.loading.folderCheck)
	}
	for _, call := range c.checks {
		active = append(active, call)
	}
	c.mu.Unlock()
	for _, call := range active {
		call.stop()
	}
	for _, call := range active {
		<-call.done
	}
	m.privateGit.Close()
}

func (call *folderCheck) wait(ctx context.Context) error {
	select {
	case <-call.done:
		return call.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// A caller can leave without canceling recovery for the next user.
func (c *startupConnections) check(ctx context.Context, m *Manager, root string) error {
	c.mu.Lock()
	for c.failed || c.loading != nil {
		c.mu.Unlock()
		if _, err := c.start(ctx, m, true); err != nil {
			return err
		}
		c.mu.Lock()
	}
	if c.closed {
		c.mu.Unlock()
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		c.mu.Unlock()
		return err
	}
	if call := c.checks[root]; call != nil {
		c.mu.Unlock()
		return call.wait(ctx)
	}
	if c.checks == nil {
		c.checks = make(map[string]*folderCheck)
	}
	life, stop := context.WithCancel(context.WithoutCancel(ctx))
	call := &folderCheck{done: make(chan struct{}), stop: stop}
	c.checks[root] = call
	c.mu.Unlock()

	go func() {
		defer func() {
			c.mu.Lock()
			call.stop()
			delete(c.checks, root)
			close(call.done)
			c.mu.Unlock()
		}()
		call.err = c.checkOne(life, m, root)
		if life.Err() != nil {
			call.err = life.Err()
		}
	}()
	return call.wait(ctx)
}

func (c *startupConnections) checkOne(ctx context.Context, m *Manager, root string) error {
	if c.index == nil {
		idx, err := scanConnections(m.placement.branchRoot)
		if err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
		return idx.held(root)
	}
	c.mu.Lock()
	d := c.index.offline[root]
	found, pending := c.pending[root]
	free := d == nil && !pending && c.index.held(root) == nil
	c.mu.Unlock()
	if free {
		return nil
	}
	coord := m.recoveryCoordinator() //nolint:contextcheck // Private Git opens once for the engine.
	if coord == nil {
		if d != nil {
			return errors.Join(ErrBranchRetained, errNoRecoveryCoordinator)
		}
		return errNoRecoveryCoordinator
	}
	if d != nil {
		// Its record was out of reach when the engine started.
		if err := endBranchWriters(ctx, root); err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
		if err := c.resume(coord, m.placement.stateRoot, root, d); err != nil {
			return errors.Join(ErrBranchRetained, err)
		}
		c.mu.Lock()
		found, pending = c.pending[root]
		c.mu.Unlock()
	}
	if err := c.settle(ctx, coord, root); err != nil {
		return err
	}
	c.mu.Lock()
	err := c.index.held(root)
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if pending {
		report := c.recoverFolder(ctx, m.placement.stateRoot, coord, found)
		if !report.Deletable() {
			return &recovery.RuntimeBlockedError{Report: report}
		}
	}
	return nil
}
