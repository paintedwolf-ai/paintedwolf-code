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
	"github.com/lycaon/lycaon/internal/projectroot"
)

// Each directory identifies one set of records. A name alone can occur
// under more than one project, including during a change of active root.
type connectionInventory struct {
	dirs    map[string]connectionSet
	roots   []folderAnchor
	prior   map[string]bool
	offline map[string]*deferredWorker
}

type connectionSet struct {
	records []adapter.RecordedConnection
	states  map[adapter.RecordedConnection]connectionState
	err     error
}

type connectionState struct {
	holder   string
	settled  bool
	settling chan struct{}
	waiting  map[string]bool
}

func (idx *connectionInventory) load(dir string) ([]adapter.RecordedConnection, error) {
	dir = filepath.Clean(dir)
	set, ok := idx.dirs[dir]
	if !ok {
		if idx.prior != nil {
			return nil, fmt.Errorf("no startup connection inventory for %s", dir)
		}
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
	closed  bool
	failed  bool
	loading *startupCheck
	pending map[string]discoveredView
	checks  map[string]*folderCheck
}

// Only the registered worker can settle its own assigned connections.
// Every other unsettled connection at this location prevents adoption.
func (idx *connectionInventory) held(root string) error {
	var errs []error
	for dir, set := range idx.dirs {
		if set.err != nil && idx.existed(root) {
			errs = append(errs, fmt.Errorf("unknown connection target under %s: %w", dir, set.err))
		}
		for _, rec := range set.records {
			state := set.states[rec]
			if !state.settled && (state.holder == "" || root != "" && state.holder != root) && idx.touches(root, rec.MountPath) {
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

// Directory membership and records are frozen after scanning. Only the
// disposition of an individual record changes while workers are running.
func (c *startupConnections) settle(ctx context.Context, coord *recovery.Coordinator, root string) error {
	idx := c.index
	for dir, set := range idx.dirs {
		if root != "" {
			c.mu.Lock()
			affected := set.affects(idx, root)
			c.mu.Unlock()
			if !affected {
				continue
			}
			if set.err == nil {
				if err := set.recheck(dir); err != nil {
					return errors.Join(ErrBranchRetained, err)
				}
			}
		}
		for _, rec := range set.records {
			if !filepath.IsAbs(rec.MountPath) || root != "" && !idx.touches(root, rec.MountPath) {
				continue
			}
			if root != "" && set.err != nil && adapter.RecheckConnection(dir, rec) != nil {
				continue
			}
			c.settleRecord(ctx, coord, set, rec)
		}
	}
	return nil
}

func (c *startupConnections) settleRecord(ctx context.Context, coord *recovery.Coordinator, set connectionSet, rec adapter.RecordedConnection) {
	c.mu.Lock()
	state := set.states[rec]
	if state.settled || len(state.waiting) != 0 || state.holder != "" {
		c.mu.Unlock()
		return
	}
	if done := state.settling; done != nil {
		c.mu.Unlock()
		<-done
		return
	}
	state.settling = make(chan struct{})
	set.states[rec] = state
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		close(state.settling)
		state.settling = nil
		set.states[rec] = state
		c.mu.Unlock()
	}()
	state.settled = coord.SettleUnassignedConnection(ctx, rec) == nil
}

func matchesView(targets map[string]string, rec adapter.RecordedConnection, view string, id adapter.AdapterID) bool {
	return rec.ViewID == view && rec.AdapterID == id && filepath.IsAbs(rec.MountPath) && targets[rec.RootID] == rec.MountPath
}

// A crash can leave the worker journal and the adapter's own record
// without the mount record that normally joins them. Only the journal
// can name the worker, and every recorded target must match its layout.
func (idx *connectionInventory) journalView(coord *recovery.Coordinator, jobID, root string, roots []projectroot.RootRef) (recovery.RecordedView, bool, error) {
	j, err := coord.LoadWorkerJournal(jobID)
	if errors.Is(err, os.ErrNotExist) {
		return recovery.RecordedView{}, false, nil
	}
	if err != nil {
		return recovery.RecordedView{}, false, err
	}
	if j.WorkerID != jobID || j.ViewID == "" {
		return recovery.RecordedView{}, false, recovery.ErrCorruptRecoveryMetadata
	}
	targets, err := branchTargetDirs(root, grantsForSources(roots))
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

// A journal can require settlement even without a view. Only a
// recognized mount or unfinished layout needs a rebuild marker.
func (idx *connectionInventory) discoverFolder(coord *recovery.Coordinator, stateRoot, job, root string) (discoveredView, error) {
	view, rebuild, err := idx.identify(coord, stateRoot, job, root)
	if err != nil {
		return discoveredView{}, err
	}
	if !rebuild {
		view.WorkerID = job
	}
	return discoveredView{root: root, view: view, rebuild: rebuild}, nil
}

// A dead mount can refuse stat even when the registered disk, layout
// and adapter records are all available outside it.
func (idx *connectionInventory) identify(coord *recovery.Coordinator, stateRoot, job, root string) (recovery.RecordedView, bool, error) {
	view, ok, err := recordedViewForBranch(coord, stateRoot, job, root, idx.load)
	if !errors.Is(err, errMissingIdentity) {
		return view, ok, err
	}
	meta, err := ReadBranchMeta(stateRoot, root)
	if err != nil {
		return view, false, err
	}
	layout, err := layoutFromJobMeta(meta)
	if err != nil {
		return view, false, err
	}
	view, ok, err = idx.journalView(coord, job, root, layout.Roots)
	if err != nil || ok {
		return view, ok, err
	}
	if meta.folderState() == folderUnfinished {
		return recovery.RecordedView{WorkerID: job}, true, nil
	}
	if released, relErr := releasedWithoutRebuildMarker(coord, job, meta); relErr != nil {
		return view, false, relErr
	} else if released {
		return recovery.RecordedView{WorkerID: job}, true, nil
	}
	return view, false, errMissingIdentity
}

// releasedWithoutRebuildMarker reports whether the worker's lifecycle journal already
// committed the release or recovery of meta's view, leaving only markBranchNeedsRebuild undone.
func releasedWithoutRebuildMarker(coord *recovery.Coordinator, jobID string, meta JobMeta) (bool, error) {
	if coord == nil || meta.folderState() != folderMounted {
		return false, nil
	}
	j, err := coord.LoadWorkerJournal(jobID)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	viewID := meta.ViewID
	if viewID == "" {
		viewID = jobID
	}
	if j.WorkerID != jobID || j.ViewID != viewID || j.ActivePhase != "" || len(j.Transitions) == 0 {
		return false, nil
	}
	last := j.Transitions[len(j.Transitions)-1]
	return last.ViewID == viewID && last.Phase == recovery.PhaseRelease && last.State == recovery.StateCommitted, nil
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
	idx.offline = make(map[string]*deferredWorker)
	reject := func(id string, err error) {
		report := recovery.WorkerRuntimeReport{
			WorkerID: id, Disposition: recovery.RuntimeRefused, Reason: recovery.ReasonInvalidMetadata, Err: err,
		}
		logWorkerRecovery(ctx, report)
		refused = append(refused, report)
	}
	for _, tree := range trees {
		idx.prior[tree.JobID] = true
		found, err := idx.discoverFolder(coord, filepath.Dir(branchRoot), tree.JobID, tree.Root)
		if errors.Is(err, ErrBranchVolumeUnavailable) {
			report := recovery.WorkerRuntimeReport{
				WorkerID: tree.JobID, Disposition: recovery.RuntimeUnresolved, Reason: recovery.ReasonVolumeUnavailable,
				Err: errors.Join(err, idx.keepOffline(coord, tree)),
			}
			logWorkerRecovery(ctx, report)
			refused = append(refused, report)
			continue
		}
		if err != nil {
			reject(tree.JobID, err)
			continue
		}
		if found.rebuild {
			view := found.view
			set := idx.dirs[filepath.Clean(view.RuntimeViewDir)]
			for _, rec := range view.Connections {
				state := set.states[rec]
				state.holder = tree.Root
				set.states[rec] = state
			}
			views = append(views, found)
		}
	}
	c.index = idx
	if err := c.settle(ctx, coord, ""); err != nil {
		return nil, nil, err
	}
	c.pending = make(map[string]discoveredView)
	for _, found := range views {
		c.pending[filepath.Clean(found.root)] = found
	}
	for _, tree := range trees {
		if idx.offline[tree.Root] != nil {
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
