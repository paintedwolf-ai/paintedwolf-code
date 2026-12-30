package session

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// ResultPaths keeps root identities and literal names for record queries.
// A captured overlay belongs to the job even if another job used the folder.
func ResultPaths(ctx context.Context, task *api.WorkerTask, round workerrecords.Round) ([]workspacebaseline.Change, error) {
	if task.ID != round.JobID || task.WorkspaceRoot == "" || round.SettledAt == "" {
		return nil, errors.New("worker result has no settled branch")
	}
	selected, err := selectPublication(task, round, true)
	if err != nil {
		return nil, err
	}
	if selected.capture {
		return capturedResultPaths(ctx, task)
	}
	if selected.id == "" {
		release, err := workspace.AcquireBranchUse(ctx, task.WorkspaceStateRoot, task.WorkspaceRoot)
		if err != nil {
			return nil, err
		}
		defer release()
		roots, err := workspace.LoadBranchRoots(task.WorkspaceRoot)
		if err != nil {
			return nil, err
		}
		return (OverlayTree{StateRoot: task.WorkspaceStateRoot}).TreeChanges(ctx, tools.SourceTree{
			BaselinePath: task.WorkspaceBaselinePath, BranchRoot: task.WorkspaceRoot, Roots: roots,
		})
	}
	_, manifest, _, err := selected.open(task, "")
	if err != nil {
		return nil, err
	}
	out := make([]workspacebaseline.Change, 0, len(manifest.Entries))
	for _, entry := range manifest.Entries {
		out = append(out, resultChange(entry.Path.RootID, entry.Path.Rel, entry.Deleted, entry.Base.Kind != layeredfs.EntryAbsent))
	}
	return out, nil
}

func capturedResultPaths(ctx context.Context, task *api.WorkerTask) ([]workspacebaseline.Change, error) {
	roots, err := workspace.LoadBranchRoots(task.WorkspaceRoot)
	if err != nil {
		return nil, err
	}
	var out []workspacebaseline.Change
	err = workspacebaseline.EachOverlayChange(ctx, task.WorkspaceBaselinePath, task.WorkspaceOverlayPath, roots, func(change workspacebaseline.OverlayChange) error {
		entry, err := overlayChangeEntry(change)
		if err != nil {
			return err
		}
		out = append(out, entry)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func overlayChangeEntry(change workspacebaseline.OverlayChange) (workspacebaseline.Change, error) {
	file := change.Final
	if file.Deleted {
		if !change.BaseExists {
			return workspacebaseline.Change{}, fmt.Errorf("deleted overlay entry %q has no baseline", change.Rel)
		}
		file = change.Base
	}
	entry := resultChange(change.RootID, change.Rel, change.Final.Deleted, change.BaseExists)
	entry.FileType = os.FileMode(file.Mode).Type()
	return entry, nil
}

func resultChange(root, rel string, deleted, existed bool) workspacebaseline.Change {
	kind := workspacebaseline.ChangeModified
	switch {
	case deleted:
		kind = workspacebaseline.ChangeDeleted
	case !existed:
		kind = workspacebaseline.ChangeCreated
	}
	return workspacebaseline.Change{RootID: root, ScopeRel: rel, Kind: kind}
}
