package workspace

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/projectroot"
)

// ErrWorkerTreeChangesUnsupported reports a worker branch whose tree kind has
// no structured divergence producer (D11).
var ErrWorkerTreeChangesUnsupported = errors.New("worker tree divergence producer unavailable")

// WorkerChangeKind classifies a changed file inside a worker workspace (D11).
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

// WorkerTreeChangeSet is the structured divergence for a live worker branch (D11).
type WorkerTreeChangeSet struct {
	Files           []WorkerFileChange
	Deleted         int
	UnmappedChanges int
}

var (
	workerDivergenceCalls   atomic.Int64
	workerChangedPathsCalls atomic.Int64
)

// WorkerChangeProducerStats reports cumulative structured producer invocations
// for V2 verification.
type WorkerChangeProducerStats struct {
	ComputeDivergenceCalls int64
	ChangedPathsCalls      int64
}

// WorkerChangeStats returns cumulative structured divergence producer call counts.
func WorkerChangeStats() WorkerChangeProducerStats {
	return WorkerChangeProducerStats{
		ComputeDivergenceCalls: workerDivergenceCalls.Load(),
		ChangedPathsCalls:      workerChangedPathsCalls.Load(),
	}
}

// ComputeWorkerTreeChanges computes structured file change marks for a live
// worker branch against its own base (D11).
//
// Layered branches use consumer.ComputeDivergence (preserving added, changed,
// renamed with previous path, and deleted counts). Materialized branches use
// EagerCopyAdapter.ChangedPaths filtered to non-directory entries (mapped to
// changed, with absent base entries counted as deleted). Directories are never
// marked as changed entries. Unmapped paths are counted in UnmappedChanges.
func ComputeWorkerTreeChanges(ctx context.Context, branchRoot string, roots []projectroot.RootRef) (WorkerTreeChangeSet, error) {
	view, ok, err := branchView(ctx, branchRoot)
	if err != nil {
		return WorkerTreeChangeSet{}, err
	}
	if !ok || view == nil || view.Core == nil {
		return WorkerTreeChangeSet{}, ErrWorkerTreeChangesUnsupported
	}
	defer parkIdleView(view)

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
	if eng, found := consumer.LookupBranchEngine(branchRoot); found && eng != nil {
		workerDivergenceCalls.Add(1)
		summary, err := eng.ComputeDivergence(ctx, "")
		if err != nil {
			return WorkerTreeChangeSet{}, err
		}
		renamedSources := make(map[layeredfs.QualifiedPath]struct{})
		for _, entry := range summary.Entries {
			if entry.Kind == consumer.DivergenceRenamed && entry.PreviousPath != nil {
				renamedSources[*entry.PreviousPath] = struct{}{}
			}
		}
		for _, entry := range summary.Entries {
			if entry.EntryKind == layeredfs.EntryDirectory {
				continue
			}
			if consumer.IsInternalStoragePath(entry.Path.Rel) {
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
			switch entry.Kind {
			case consumer.DivergenceAdded:
				out.Files = append(out.Files, WorkerFileChange{
					RootID: rootID,
					Path:   rel,
					Kind:   WorkerChangeAdded,
				})
			case consumer.DivergenceDeleted:
				if _, wasRenamed := renamedSources[entry.Path]; wasRenamed {
					continue
				}
				inBase, err := view.Core.HasBase(entry.Path)
				if err != nil {
					return WorkerTreeChangeSet{}, err
				}
				if inBase {
					out.Deleted++
				}
			case consumer.DivergenceRenamed:
				renamedFrom := formatRenamedFrom(roots, rootID, entry.PreviousPath)
				out.Files = append(out.Files, WorkerFileChange{
					RootID:      rootID,
					Path:        rel,
					Kind:        WorkerChangeRenamed,
					RenamedFrom: renamedFrom,
				})
			default:
				out.Files = append(out.Files, WorkerFileChange{
					RootID: rootID,
					Path:   rel,
					Kind:   WorkerChangeChanged,
				})
			}
		}
	} else {
		workerChangedPathsCalls.Add(1)
		changed, _, err := adapter.NewEagerCopyAdapter().ChangedPaths(ctx, view.ViewID)
		if err != nil {
			return WorkerTreeChangeSet{}, err
		}
		for _, qp := range changed {
			if consumer.IsInternalStoragePath(qp.Rel) {
				continue
			}
			rel := cleanWorkerRel(qp.Rel)
			if rel == "" {
				continue
			}
			rootID, mapped := mapRoot(qp.RootID)
			if !mapped {
				out.UnmappedChanges++
				continue
			}
			abs := filepath.Join(rootsByID[rootID].Path, filepath.FromSlash(rel))
			live, statErr := os.Lstat(abs)
			switch {
			case errors.Is(statErr, fs.ErrNotExist):
				inBase, err := view.Core.HasBase(qp)
				if err != nil {
					return WorkerTreeChangeSet{}, err
				}
				if inBase {
					out.Deleted++
				}
			case statErr != nil:
				return WorkerTreeChangeSet{}, statErr
			case live.IsDir():
				// Directories are never marked themselves (D11).
				continue
			default:
				out.Files = append(out.Files, WorkerFileChange{
					RootID: rootID,
					Path:   rel,
					Kind:   WorkerChangeChanged,
				})
			}
		}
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
	trimmed := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "/")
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
