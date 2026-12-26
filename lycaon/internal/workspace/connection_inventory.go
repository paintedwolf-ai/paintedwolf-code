package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// Each directory identifies one set of records. A name alone can occur
// under more than one project, including during a change of active root.
type connectionInventory struct {
	dirs  map[string]connectionSet
	roots []folderAnchor
	prior map[string]bool
}

type connectionSet struct {
	records []adapter.RecordedConnection
	states  map[adapter.RecordedConnection]connectionState
	err     error
	changed error
}

type connectionState struct {
	owner   string
	settled bool
	offline bool
}

func (idx *connectionInventory) load(dir string) ([]adapter.RecordedConnection, error) {
	dir = filepath.Clean(dir)
	set, ok := idx.dirs[dir]
	if !ok {
		set.records, set.err = adapter.LoadRecordedConnections(dir)
		set.states = make(map[adapter.RecordedConnection]connectionState)
		idx.dirs[dir] = set
	}
	return set.records, set.err
}

func scanConnections(branchRoot string) (*connectionInventory, error) {
	roots, err := folderAnchors(filepath.Dir(branchRoot))
	if err != nil {
		return nil, err
	}
	idx := &connectionInventory{dirs: make(map[string]connectionSet), roots: roots}
	base := filepath.Join(branchRoot, adapterRuntimeDirName)
	projects, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if err != nil {
		return nil, err
	}
	for _, project := range projects {
		if project.Type()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("linked adapter project %s", project.Name())
		}
		if !project.IsDir() {
			continue
		}
		parent := filepath.Join(base, project.Name())
		entries, err := os.ReadDir(parent)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.Type()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("linked adapter directory %s", filepath.Join(parent, entry.Name()))
			}
			if entry.IsDir() {
				// Keep read failures in the inventory alongside their directory.
				_, _ = idx.load(filepath.Join(parent, entry.Name()))
			}
		}
	}
	return idx, nil
}

// Startup is the only time every connection belongs to an earlier process.
// Keep the outstanding records, never later arrivals with the same names.
type startupConnections struct {
	mu      sync.Mutex
	index   *connectionInventory
	failed  bool
	pending map[string]discoveredView
}

// Only the registered worker can settle its own assigned connections.
// Every other unsettled connection at this location prevents adoption.
func (idx *connectionInventory) held(root string) error {
	var errs []error
	for dir, set := range idx.dirs {
		if set.err != nil && idx.existed(root) {
			errs = append(errs, fmt.Errorf("unknown connection target under %s: %w", dir, set.err))
		}
		if set.changed != nil && set.affects(idx, root) {
			errs = append(errs, set.changed)
		}
		for _, rec := range set.records {
			state := set.states[rec]
			if !state.settled && (state.owner == "" || root != "" && state.owner != root) && idx.touches(root, rec.MountPath) {
				errs = append(errs, fmt.Errorf("unsettled connection %s at %s", dir, rec.MountPath))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, err)
	}
	return nil
}

func (set connectionSet) confirm(rec adapter.RecordedConnection) {
	state := set.states[rec]
	state.settled = true
	set.states[rec] = state
}

func (set connectionSet) recheck(dir string) error {
	latest, err := adapter.LoadRecordedConnections(dir)
	if err != nil {
		return err
	}
	// A settled sibling may still be on disk. Only a new identity
	// means someone else has registered since discovery.
	for _, now := range latest {
		if !slices.Contains(set.records, now) {
			return fmt.Errorf("connection identity changed in %s", dir)
		}
	}
	return nil
}

func (set connectionSet) affects(idx *connectionInventory, root string) bool {
	return slices.ContainsFunc(set.records, func(rec adapter.RecordedConnection) bool {
		return !set.states[rec].settled && idx.touches(root, rec.MountPath)
	})
}

func (idx *connectionInventory) settle(ctx context.Context, coord *recovery.Coordinator, root string) {
	for dir, set := range idx.dirs {
		if root != "" {
			if !set.affects(idx, root) {
				continue
			}
			if set.err == nil {
				set.changed = set.recheck(dir)
				idx.dirs[dir] = set
				if set.changed != nil {
					continue
				}
			}
		}
		for _, rec := range set.records {
			state := set.states[rec]
			if state.settled || state.offline || state.owner != "" || !filepath.IsAbs(rec.MountPath) {
				continue
			}
			if root != "" {
				if !idx.touches(root, rec.MountPath) {
					continue
				}
				if set.err != nil && adapter.RecheckConnection(dir, rec) != nil {
					continue
				}
			}
			if coord.SettleUnassignedConnection(ctx, rec) == nil {
				set.confirm(rec)
			}
		}
	}
}

func matchesView(targets map[string]string, rec adapter.RecordedConnection, view string, id adapter.AdapterID) bool {
	return rec.ViewID == view && rec.AdapterID == id && filepath.IsAbs(rec.MountPath) && targets[rec.RootID] == rec.MountPath
}

// A crash can leave the worker journal and the adapter's own record
// without the mount record that normally joins them. Only the journal
// can name the worker, and every recorded target must match its layout.
func (idx *connectionInventory) journalView(coord *recovery.Coordinator, tree JobTree) (recovery.RecordedView, bool, error) {
	j, err := coord.LoadWorkerJournal(tree.JobID)
	if errors.Is(err, os.ErrNotExist) {
		return recovery.RecordedView{}, false, nil
	}
	if err != nil {
		return recovery.RecordedView{}, false, err
	}
	if j.WorkerID != tree.JobID || j.ViewID == "" {
		return recovery.RecordedView{}, false, recovery.ErrCorruptRecoveryMetadata
	}
	targets, err := branchTargetDirs(tree.Root, grantsForSources(tree.Roots))
	if err != nil {
		return recovery.RecordedView{}, false, err
	}
	var match recovery.RecordedView
	for dir, set := range idx.dirs {
		if set.err != nil || len(set.records) == 0 || filepath.Base(dir) != j.ViewID {
			continue
		}
		var paths []string
		for _, rec := range set.records {
			if !matchesView(targets, rec, j.ViewID, j.AdapterID) {
				break
			}
			paths = append(paths, rec.MountPath)
		}
		if len(paths) != len(set.records) {
			continue
		}
		if match.ViewID != "" {
			return recovery.RecordedView{}, false, recovery.ErrCorruptRecoveryMetadata
		}
		match = recovery.RecordedView{
			WorkerID: j.WorkerID, ViewID: j.ViewID, TaskID: j.TaskID, ProjectID: j.ProjectID,
			AdapterID: j.AdapterID, Mounted: true, RuntimeViewDir: dir, BackingDir: j.BackingDir,
			MountPaths: paths, Connections: set.records,
		}
	}
	return match, match.ViewID != "", nil
}

func (c *startupConnections) discover(ctx context.Context, branchRoot string, coord *recovery.Coordinator, journals []string) ([]discoveredView, []recovery.WorkerRuntimeReport, error) {
	trees, err := ListJobTrees(ctx, branchRoot)
	if err != nil {
		return nil, nil, err
	}
	idx, err := scanConnections(branchRoot)
	if err != nil {
		return nil, nil, err
	}
	idx.prior = make(map[string]bool)
	var views []discoveredView
	var refused []recovery.WorkerRuntimeReport
	offline := make(map[string]bool)
	reject := func(id string, err error) {
		report := recovery.WorkerRuntimeReport{
			WorkerID: id, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
		}
		logWorkerRecovery(ctx, report)
		refused = append(refused, report)
	}
	for _, tree := range trees {
		idx.prior[tree.JobID] = true
		view, ok, err := recordedViewForBranch(coord, filepath.Dir(branchRoot), tree.JobID, tree.Root, idx.load)
		if errors.Is(err, ErrBranchVolumeUnavailable) {
			offline[tree.Root] = true
			report := recovery.WorkerRuntimeReport{
				WorkerID: tree.JobID, Disposition: recovery.RuntimeUnresolved, Reason: recovery.ReasonVolumeUnavailable,
				Err: errors.Join(err, idx.keepOffline(coord, tree)),
			}
			logWorkerRecovery(ctx, report)
			refused = append(refused, report)
			continue
		}
		if errors.Is(err, errMissingIdentity) && !tree.Unavailable {
			view, ok, err = idx.journalView(coord, tree)
			if !ok && err == nil {
				err = errMissingIdentity
			}
		}
		if errors.Is(err, errMissingIdentity) && !tree.Unavailable {
			meta, readErr := ReadBranchMeta(filepath.Dir(branchRoot), tree.Root)
			if readErr == nil && meta.folderState() == folderUnfinished {
				// A copy or a connection that never reached registration.
				// Journal recovery must still confirm settlement.
				views = append(views, discoveredView{root: tree.Root, view: recovery.RecordedView{WorkerID: tree.JobID}})
				continue
			}
			err = errors.Join(err, readErr)
		}
		if err != nil {
			reject(tree.JobID, err)
			continue
		}
		if ok {
			set := idx.dirs[filepath.Clean(view.RuntimeViewDir)]
			for _, rec := range view.Connections {
				state := set.states[rec]
				state.owner = tree.Root
				set.states[rec] = state
			}
			views = append(views, discoveredView{view: view, root: tree.Root})
		}
	}
	idx.settle(ctx, coord, "")
	c.index = idx
	c.pending = make(map[string]discoveredView)
	for _, found := range views {
		c.pending[filepath.Clean(found.root)] = found
	}
	for _, tree := range trees {
		if offline[tree.Root] {
			continue
		}
		if err := idx.held(tree.Root); err != nil {
			reject(tree.JobID, err)
		}
	}
	// A recovery journal can outlive both the tree and its metadata.
	// Its location cannot rule out an unassigned connection.
	for _, id := range journals {
		if idx.prior[id] {
			continue
		}
		idx.prior[id] = true
		if err := idx.held(""); err != nil {
			reject(id, err)
		}
	}
	return views, refused, nil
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
	for dir, set := range idx.dirs {
		unknown := err != nil && filepath.Base(filepath.Dir(dir)) == tree.ProjectKey
		for _, rec := range set.records {
			_, targets := relativeAddress(tree.Root, rec.MountPath)
			if unknown || targets || views[rec.ViewID] || views[filepath.Base(dir)] {
				state := set.states[rec]
				state.offline = true
				set.states[rec] = state
			}
		}
	}
	return err
}
