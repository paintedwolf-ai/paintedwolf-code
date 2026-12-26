package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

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

type connectionHold struct {
	target string
	err    error
}

// Installed once before any worker runs. A failed read leaves the target
// unknown, so it excludes every folder for this start.
type connectionHolds []connectionHold

func (holds connectionHolds) check(root string) error {
	if len(holds) == 0 {
		return nil
	}
	var errs []error
	for _, hold := range holds {
		if hold.target == "" || fspath.NewRootMatcher(root).Contains(hold.target) || fspath.NewRootMatcher(hold.target).Contains(root) {
			errs = append(errs, fmt.Errorf("%w: worker folder %s: %w", ErrBranchRetained, root, hold.err))
		}
	}
	return errors.Join(errs...)
}

func (idx connectionInventory) settleUnassigned(ctx context.Context, coord *recovery.Coordinator, assigned map[string]string) connectionHolds {
	var holds connectionHolds
	for dir, set := range idx {
		if set.err != nil {
			holds = append(holds, connectionHold{err: fmt.Errorf("unknown connection target under %s: %w", dir, set.err)})
			continue
		}
		for _, rec := range set.records {
			if !filepath.IsAbs(rec.MountPath) {
				holds = append(holds, connectionHold{err: fmt.Errorf("invalid connection target under %s", dir)})
				continue
			}
			if assigned[dir] == rec.ViewID {
				continue
			}
			if err := coord.SettleUnassignedConnection(ctx, rec); err != nil {
				holds = append(holds, connectionHold{rec.MountPath, fmt.Errorf("connection %s at %s: %w", dir, rec.MountPath, err)})
			}
		}
	}
	return holds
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
	m.foreignMounts = idx.settleUnassigned(ctx, coord, assigned)
	for _, tree := range trees {
		if err := m.foreignMounts.check(tree.Root); err != nil {
			reject(tree.JobID, err)
		}
	}
	return views, refused, nil
}
