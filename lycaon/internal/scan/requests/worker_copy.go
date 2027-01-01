package requests

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/access"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/workspace"
)

// The path resolver addresses a branch as a single synthetic root. Recover
// the project root ID from its layout, never from a display label.
func branchTarget(scope access.CallerScope, tc tools.ToolContext, resolved projectpaths.Resolved, modelPath string) (folder, string, error) {
	target, rel, ok, err := resolveBranchTarget(scope, tc, resolved)
	if err != nil {
		return folder{}, "", err
	}
	if !ok {
		return folder{}, "", &toolrejection.ToolReject{Code: policycode.SandboxReadPathDenied, Data: map[string]any{"path": modelPath}}
	}
	return target, rel, nil
}

func resolveBranchTarget(scope access.CallerScope, tc tools.ToolContext, resolved projectpaths.Resolved) (folder, string, bool, error) {
	if resolved.Root.ID != projectroot.WorkerBranchRootID || tc.Identity.WorkerJobID == "" ||
		scope.WorkerID == "" || scope.ParentID == "" || scope.ProjectID == "" {
		return folder{}, "", false, nil
	}
	refs, err := workspace.BranchRootRefs(tc.Source.WorkerBranchRoot)
	if err != nil {
		return folder{}, "", false, err
	}
	if len(refs) == 0 {
		return folder{}, "", false, nil
	}
	root := refs[0]
	if len(refs) > 1 {
		var ok bool
		root, ok = projectroot.RootForBranchRel(refs, resolved.ScopeRel)
		if !ok {
			return folder{}, "", false, nil
		}
	}
	active, err := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	if err != nil || root.ID != active.ID || root.Outside {
		return folder{}, "", false, nil //nolint:nilerr // Without an active folder the path is in none.
	}
	rel := projectroot.ScopeRel(root, resolved.Abs)
	if !filepath.IsLocal(rel) {
		return folder{}, "", false, nil
	}
	for _, known := range scope.Folders {
		if known.RootID != root.ID || known.Incarnation == "" {
			continue
		}
		dir, err := scanbase.CanonicalPath(root.Path)
		if err != nil {
			return folder{}, "", false, err
		}
		if dir == known.CanonicalPath {
			return folder{}, "", false, fmt.Errorf("worker scan requires an isolated folder")
		}
		owner := &scanbase.WorkerSource{
			WorkerID: scope.WorkerID, JobID: tc.Identity.WorkerJobID, ParentSessionID: scope.ParentID,
			ProjectID: scope.ProjectID, RootID: root.ID, Incarnation: known.Incarnation, ProjectRoot: known.CanonicalPath,
		}
		root.Path = dir
		return folder{root: root, worker: owner, authority: known}, rel, true, nil
	}
	return folder{}, "", false, nil
}

// Only materialize permitted files from a private directory target.
func (f folder) workerFiles(ctx context.Context, coord scanbase.ScanCoordinator, snapshot string, paths []string) ([]string, error) {
	var files []string
	for _, target := range paths {
		entries, err := coord.SnapshotStore().EntriesUnder(ctx, snapshot, f.root.Path, target)
		if err != nil {
			return nil, err
		}
		start := len(files)
		for _, entry := range entries {
			if f.authority.Inventory.PathReadable(entry.Path) {
				files = append(files, entry.Path)
			}
		}
		if len(files) == start {
			return nil, &toolrejection.ToolReject{Code: policycode.SandboxReadPathDenied, Data: map[string]any{"path": target}}
		}
	}
	return scanbase.NormalizeScanPaths(files), nil
}
