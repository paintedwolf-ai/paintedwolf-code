package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// Each directory identifies one set of records. A name alone can occur
// under more than one project, including during a change of active root.
type connectionInventory map[string]connectionSet

type connectionSet struct {
	records []adapter.RecordedConnection
	err     error
}

func (idx connectionInventory) load(dir string) ([]adapter.RecordedConnection, error) {
	dir = filepath.Clean(dir)
	set, ok := idx[dir]
	if !ok {
		set.records, set.err = adapter.LoadRecordedConnections(dir)
		idx[dir] = set
	}
	return set.records, set.err
}

func scanConnections(base string) (connectionInventory, error) {
	idx := make(connectionInventory)
	projects, err := os.ReadDir(base)
	if errors.Is(err, os.ErrNotExist) {
		return idx, nil
	}
	if err != nil {
		return nil, err
	}
	for _, project := range projects {
		if !project.IsDir() {
			continue
		}
		parent := filepath.Join(base, project.Name())
		entries, err := os.ReadDir(parent)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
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
	index   connectionInventory
	failed  bool
	pending map[string]JobTree
}

func touches(root, target string) bool {
	return !filepath.IsAbs(target) || fspath.NewRootMatcher(root).Contains(target) || fspath.NewRootMatcher(target).Contains(root)
}

func (idx connectionInventory) held(root string) error {
	var errs []error
	for dir, set := range idx {
		if set.err != nil {
			errs = append(errs, fmt.Errorf("unknown connection target under %s: %w", dir, set.err))
		}
		for _, rec := range set.records {
			if touches(root, rec.MountPath) {
				errs = append(errs, fmt.Errorf("unsettled connection %s at %s", dir, rec.MountPath))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, err)
	}
	return nil
}

func (idx connectionInventory) settle(ctx context.Context, coord *recovery.Coordinator, root string) {
	for dir, set := range idx {
		if root != "" {
			if set.err == nil && !slices.ContainsFunc(set.records, func(rec adapter.RecordedConnection) bool {
				return touches(root, rec.MountPath)
			}) {
				continue
			}
			latest, err := adapter.LoadRecordedConnections(dir)
			if err != nil {
				set.err = err
				idx[dir] = set
				continue
			}
			set.err = nil
			if len(set.records) == 0 && len(latest) != 0 {
				set.err = fmt.Errorf("cannot identify original connection in %s", dir)
				idx[dir] = set
				continue
			}
			// A later registration at the same address cannot stand in for
			// the original. Never ask the adapter to stop the replacement.
			for _, now := range latest {
				if !slices.Contains(set.records, now) {
					set.err = fmt.Errorf("connection identity changed in %s", dir)
					break
				}
			}
			if set.err != nil {
				idx[dir] = set
				continue
			}
		}
		if set.err != nil {
			continue
		}
		set.records = slices.DeleteFunc(set.records, func(rec adapter.RecordedConnection) bool {
			return filepath.IsAbs(rec.MountPath) && (root == "" || touches(root, rec.MountPath)) &&
				coord.SettleUnassignedConnection(ctx, rec) == nil
		})
		if len(set.records) == 0 {
			delete(idx, dir)
		} else {
			idx[dir] = set
		}
	}
}

// A crash can leave the worker journal and the adapter's own record
// without the mount record that normally joins them. Only the journal
// can name the worker, and every recorded target must match its layout.
func (idx connectionInventory) journalView(coord *recovery.Coordinator, tree JobTree) (recovery.RecordedView, bool, error) {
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
	for dir, set := range idx {
		if len(set.records) == 0 || filepath.Base(dir) != j.ViewID {
			continue
		}
		var paths []string
		for _, rec := range set.records {
			if rec.ViewID != j.ViewID || rec.AdapterID != j.AdapterID || targets[rec.RootID] != rec.MountPath {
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

func (m *Manager) discoverRecordedViews(ctx context.Context, coord *recovery.Coordinator) ([]discoveredView, []recovery.WorkerRuntimeReport, error) {
	trees, err := ListJobTrees(ctx, m.branchRoot)
	if err != nil {
		return nil, nil, err
	}
	idx, err := scanConnections(filepath.Join(m.branchRoot, adapterRuntimeDirName))
	if err != nil {
		return nil, nil, err
	}
	assigned := make(map[string]string)
	var views []discoveredView
	var refused []recovery.WorkerRuntimeReport
	reject := func(id string, err error) {
		report := recovery.WorkerRuntimeReport{
			WorkerID: id, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
		}
		logWorkerRecovery(ctx, report)
		refused = append(refused, report)
	}
	for _, tree := range trees {
		view, ok, err := recordedViewForBranch(coord, tree.JobID, tree.Root, idx.load)
		if errors.Is(err, errMissingIdentity) && !tree.Unavailable {
			view, ok, err = idx.journalView(coord, tree)
			if !ok && err == nil {
				err = errMissingIdentity
			}
		}
		if errors.Is(err, errMissingIdentity) && !tree.Unavailable {
			meta, readErr := LoadJobMeta(enginepaths.MetaDirForBranchRoot(tree.Root))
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
			assigned[filepath.Clean(view.RuntimeViewDir)] = view.ViewID
			views = append(views, discoveredView{view: view, root: tree.Root})
		}
	}
	// Only the exact runtime directory and view already registered with
	// recovery belong to its journal. It settles recorded writers first.
	for dir, id := range assigned {
		set := idx[dir]
		set.records = slices.DeleteFunc(slices.Clone(set.records), func(rec adapter.RecordedConnection) bool {
			return rec.ViewID == id && filepath.IsAbs(rec.MountPath)
		})
		idx[dir] = set
	}
	idx.settle(ctx, coord, "")
	m.connections.index = idx
	m.connections.pending = make(map[string]JobTree)
	for _, tree := range trees {
		if err := idx.held(tree.Root); err != nil {
			m.connections.pending[filepath.Clean(tree.Root)] = tree
			reject(tree.JobID, err)
		}
	}
	return views, refused, nil
}
