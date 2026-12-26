package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// The original registration is the only one startup may settle.
type deferredWorker struct {
	mounts  []recovery.MountIdentityRecord
	journal recovery.WorkerLifecycleJournal
	err     error
}

// Missing media prevents matching a mount to the layout. Neither a view
// named by its records nor a connection targeting that tree is an orphan.
func (idx *connectionInventory) keepOffline(coord *recovery.Coordinator, tree JobTree) error {
	views := map[string]bool{tree.JobID: true}
	journal, err := coord.LoadWorkerJournal(tree.JobID)
	if err == nil {
		views[journal.ViewID] = true
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	mounts, mountErr := coord.ListMountIdentities(tree.JobID)
	for _, mount := range mounts {
		views[mount.ViewID] = true
	}
	err = errors.Join(err, mountErr)
	idx.offline[tree.Root] = &deferredWorker{mounts: mounts, journal: journal, err: err}
	for dir, set := range idx.dirs {
		unknown := err != nil && filepath.Base(filepath.Dir(dir)) == tree.ProjectKey
		for _, rec := range set.records {
			_, targets := relativeAddress(tree.Root, rec.MountPath)
			if unknown || targets || views[rec.ViewID] || views[filepath.Base(dir)] {
				state := set.states[rec]
				if state.waiting == nil {
					state.waiting = make(map[string]bool)
				}
				state.waiting[tree.Root] = true
				set.states[rec] = state
			}
		}
	}
	return err
}

func (d *deferredWorker) recheck(coord *recovery.Coordinator, job string) error {
	if d.err != nil {
		return d.err
	}
	journal, err := coord.LoadWorkerJournal(job)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	mounts, err := coord.ListMountIdentities(job)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(journal, d.journal) || !reflect.DeepEqual(mounts, d.mounts) {
		return fmt.Errorf("worker registration changed for %s", job)
	}
	return nil
}

func (c *startupConnections) resume(ctx context.Context, m *Manager, root string) error {
	idx := c.index
	d := idx.offline[root]
	coord := m.recoveryCoordinator() //nolint:contextcheck // The coordinator is shared across jobs.
	if coord == nil {
		return errNoRecoveryCoordinator
	}
	job := BranchName(root)
	if err := d.recheck(coord, job); err != nil {
		return err
	}
	for dir, set := range idx.dirs {
		for _, rec := range set.records {
			if !set.states[rec].waiting[root] {
				continue
			}
			if set.err != nil {
				return set.err
			}
			if err := set.recheck(dir); err != nil {
				return err
			}
			if err := adapter.RecheckConnection(dir, rec); err != nil {
				return err
			}
		}
	}
	meta, err := ReadBranchMeta(m.stateRoot, root)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	view, ok, err := recordedViewForBranch(coord, m.stateRoot, job, root, idx.load)
	if errors.Is(err, errMissingIdentity) {
		layout, layoutErr := layoutFromJobMeta(meta)
		if layoutErr != nil {
			return layoutErr
		}
		view, ok, err = idx.journalView(coord, JobTree{JobID: job, Root: root, Roots: layout.Roots})
		if !ok && err == nil && meta.folderState() != folderUnfinished {
			return errMissingIdentity
		}
	}
	if err != nil {
		return err
	}
	if !ok {
		view.WorkerID = job
	}
	for dir, set := range idx.dirs {
		for _, rec := range set.records {
			state := set.states[rec]
			if !state.waiting[root] {
				continue
			}
			delete(state.waiting, root)
			if dir == view.RuntimeViewDir && slices.Contains(view.Connections, rec) || d.owns(dir, rec) {
				state.owner = root
			}
			set.states[rec] = state
		}
	}
	delete(idx.offline, root)
	c.pending[root] = discoveredView{view: view, root: root, materialized: meta.folderState() == folderMaterialized}
	return nil
}

func (d *deferredWorker) owns(dir string, rec adapter.RecordedConnection) bool {
	return slices.ContainsFunc(d.mounts, func(id recovery.MountIdentityRecord) bool {
		return id.RuntimeViewDir == dir && slices.Contains(id.Connections, rec)
	})
}
