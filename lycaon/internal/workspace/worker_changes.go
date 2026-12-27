package workspace

import (
	"context"
	"errors"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// ErrWorkerTreeChangesUnsupported reports a worker branch whose tree kind has
// no structured divergence producer.
var ErrWorkerTreeChangesUnsupported = errors.New("worker tree divergence producer unavailable")

// WorkerChangeKind classifies a changed file inside a worker workspace.
type WorkerChangeKind string

const (
	WorkerChangeAdded   WorkerChangeKind = "added"
	WorkerChangeChanged WorkerChangeKind = "changed"
	WorkerChangeRenamed WorkerChangeKind = "renamed"
)

// WorkerFileChange describes one changed file in a worker workspace.
type WorkerFileChange struct {
	RootID      string
	Path        string
	Kind        WorkerChangeKind
	RenamedFrom string
}

// WorkerTreeChangeSet is the structured divergence for a live worker branch.
type WorkerTreeChangeSet struct {
	Files           []WorkerFileChange
	Deleted         int
	UnmappedChanges int
}

// ComputeWorkerTreeChanges computes structured file change marks for a live
// worker branch against its own base.
//
// Mounted views also carry additions and rename origins. Copies mark live files as changed.
func ComputeWorkerTreeChanges(ctx context.Context, stateRoot, branchRoot string, roots []projectroot.RootRef) (_ WorkerTreeChangeSet, err error) {
	view, ok, err := branchView(ctx, stateRoot, branchRoot)
	if err != nil {
		return WorkerTreeChangeSet{}, err
	}
	if !ok || view == nil || view.Core == nil {
		return WorkerTreeChangeSet{}, ErrWorkerTreeChangesUnsupported
	}
	defer view.close(ctx, &err)

	rootsByID := make(map[string]projectroot.RootRef, len(roots))
	for _, r := range roots {
		rootsByID[r.ID] = r
	}
	mapRoot := func(rootID string) (string, bool) {
		if rootID != "" {
			if _, exists := rootsByID[rootID]; exists {
				return rootID, true
			}
			return "", false
		}
		if len(roots) == 1 {
			return roots[0].ID, true
		}
		return "", false
	}

	var out WorkerTreeChangeSet
	changes, mounted, err := view.liveChanges(ctx, branchRoot)
	if err != nil {
		return WorkerTreeChangeSet{}, err
	}
	renamedSources := make(map[layeredfs.QualifiedPath]bool)
	for _, entry := range changes {
		if entry.PreviousPath != nil && !entry.Deleted {
			renamedSources[*entry.PreviousPath] = true
		}
	}
	for _, entry := range changes {
		if entry.Kind == layeredfs.EntryDirectory || consumer.IsInternalStoragePath(entry.Path.Rel) {
			continue
		}
		rel := cleanWorkerRel(entry.Path.Rel)
		if rel == "" {
			continue
		}
		rootID, mapped := mapRoot(entry.Path.RootID)
		if !mapped {
			out.UnmappedChanges++
			continue
		}
		if entry.Deleted {
			if !renamedSources[entry.Path] {
				out.Deleted++
			}
			continue
		}
		mark := WorkerFileChange{RootID: rootID, Path: rel, Kind: WorkerChangeChanged}
		if entry.PreviousPath != nil {
			mark.Kind = WorkerChangeRenamed
			mark.RenamedFrom = formatRenamedFrom(roots, rootID, entry.PreviousPath)
		} else if mounted && entry.Added {
			mark.Kind = WorkerChangeAdded
		}
		out.Files = append(out.Files, mark)
	}
	sort.Slice(out.Files, func(i, j int) bool {
		if out.Files[i].RootID != out.Files[j].RootID {
			return out.Files[i].RootID < out.Files[j].RootID
		}
		return out.Files[i].Path < out.Files[j].Path
	})
	return out, nil
}

func cleanWorkerRel(raw string) string {
	trimmed := strings.TrimPrefix(filepath.ToSlash(raw), "/")
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return cleaned
}

func formatRenamedFrom(roots []projectroot.RootRef, currentRootID string, prev *layeredfs.QualifiedPath) string {
	if prev == nil {
		return ""
	}
	rel := cleanWorkerRel(prev.Rel)
	if rel == "" {
		return ""
	}
	if prev.RootID != "" && prev.RootID != currentRootID {
		return projectroot.DisplayPath(roots, currentRootID, prev.RootID, rel)
	}
	return rel
}
