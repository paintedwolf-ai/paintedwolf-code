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
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

// Each directory identifies one set of records. A name alone can occur
// under more than one project, including during a change of active root.
type connectionInventory map[string]connectionSet

type connectionSet struct {
	records []adapter.RecordedConnection
	states  map[adapter.RecordedConnection]connectionState
	err     error
}

type connectionState struct {
	owner   string
	settled bool
}

func (idx connectionInventory) load(dir string) ([]adapter.RecordedConnection, error) {
	dir = filepath.Clean(dir)
	set, ok := idx[dir]
	if !ok {
		set.records, set.err = adapter.LoadRecordedConnections(dir)
		set.states = make(map[adapter.RecordedConnection]connectionState)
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
	index   connectionInventory
	failed  bool
	pending map[string]discoveredView
}

// Both addresses come from the host's layout. Walking a recorded mount
// here could hang discovery on the server it is trying to settle.
func touches(root, target string) bool {
	if !filepath.IsAbs(target) {
		return true
	}
	a, b := filepath.Clean(root), filepath.Clean(target)
	return withinAddress(a, b) || withinAddress(b, a)
}

func withinAddress(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	return err == nil && (rel == "." || filepath.IsLocal(rel))
}

// Only the registered worker can settle its own assigned connections.
// Every other unsettled connection at this location prevents adoption.
func (idx connectionInventory) held(root string) error {
	var errs []error
	for dir, set := range idx {
		if set.err != nil {
			errs = append(errs, fmt.Errorf("unknown connection target under %s: %w", dir, set.err))
		}
		for _, rec := range set.records {
			state := set.states[rec]
			if !state.settled && state.owner != root && touches(root, rec.MountPath) {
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

func (idx connectionInventory) settle(ctx context.Context, coord *recovery.Coordinator, root string) {
	for dir, set := range idx {
		if root != "" {
			if set.err == nil && !slices.ContainsFunc(set.records, func(rec adapter.RecordedConnection) bool {
				return !set.states[rec].settled && touches(root, rec.MountPath)
			}) {
				continue
			}
			set.err = set.recheck(dir)
			idx[dir] = set
		}
		if set.err != nil {
			continue
		}
		for _, rec := range set.records {
			state := set.states[rec]
			if state.settled || state.owner != "" || !filepath.IsAbs(rec.MountPath) || root != "" && !touches(root, rec.MountPath) {
				continue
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

func (m *Manager) discoverRecordedViews(ctx context.Context, coord *recovery.Coordinator) ([]discoveredView, []recovery.WorkerRuntimeReport, error) {
	trees, err := ListJobTrees(ctx, m.branchRoot)
	if err != nil {
		return nil, nil, err
	}
	idx, err := scanConnections(filepath.Join(m.branchRoot, adapterRuntimeDirName))
	if err != nil {
		return nil, nil, err
	}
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
			set := idx[filepath.Clean(view.RuntimeViewDir)]
			for _, rec := range view.Connections {
				set.states[rec] = connectionState{owner: tree.Root}
			}
			views = append(views, discoveredView{view: view, root: tree.Root})
		}
	}
	idx.settle(ctx, coord, "")
	m.connections.index = idx
	m.connections.pending = make(map[string]discoveredView)
	for _, found := range views {
		m.connections.pending[filepath.Clean(found.root)] = found
	}
	for _, tree := range trees {
		if err := idx.held(tree.Root); err != nil {
			reject(tree.JobID, err)
		}
	}
	return views, refused, nil
}
