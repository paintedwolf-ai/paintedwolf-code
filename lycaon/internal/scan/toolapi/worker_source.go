package toolapi

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/workspace"
)

// A private scan belongs to one worker across its rounds. Reading it after
// promotion still requires the original project folder and incarnation.
func (s CallerScope) workerFolder(source *scanbase.WorkerSource) (AuthorizedFolder, bool) {
	if !s.Enforced || source.ProjectID == "" || source.ProjectRoot == "" || source.ProjectID != s.ProjectID || source.ParentSessionID == "" ||
		source.WorkerID == "" || source.JobID == "" || source.RootID == "" || source.Incarnation == "" {
		return AuthorizedFolder{}, false
	}
	if s.workerID != "" {
		if s.workerID != source.WorkerID || s.parentID != source.ParentSessionID {
			return AuthorizedFolder{}, false
		}
	} else if s.parentID != "" || s.sessionID != source.ParentSessionID {
		return AuthorizedFolder{}, false
	}
	folder, ok := s.FolderForPath(source.ProjectRoot)
	return folder, ok && folder.RootID == source.RootID && folder.Incarnation == source.Incarnation
}

// The path resolver addresses a branch as a single synthetic root. Recover
// the project root ID from its layout, never from a display label.
func (s CallerScope) branchTarget(tc tools.ToolContext, resolved projectpaths.Resolved, modelPath string) (scanFolder, string, error) {
	folder, rel, ok, err := s.resolveBranchTarget(tc, resolved)
	if err != nil {
		return scanFolder{}, "", err
	}
	if !ok {
		return scanFolder{}, "", &toolrejection.ToolReject{Code: policycode.SandboxReadPathDenied, Data: map[string]any{"path": modelPath}}
	}
	return folder, rel, nil
}

func (s CallerScope) resolveBranchTarget(tc tools.ToolContext, resolved projectpaths.Resolved) (scanFolder, string, bool, error) {
	if resolved.Root.ID != projectroot.WorkerBranchRootID || tc.Identity.WorkerJobID == "" ||
		s.workerID == "" || s.parentID == "" || s.ProjectID == "" {
		return scanFolder{}, "", false, nil
	}
	refs, err := workspace.BranchRootRefs(tc.Source.WorkerBranchRoot)
	if err != nil {
		return scanFolder{}, "", false, err
	}
	if len(refs) == 0 {
		return scanFolder{}, "", false, nil
	}
	root := refs[0]
	if len(refs) > 1 {
		var ok bool
		root, ok = projectroot.RootForBranchRel(refs, resolved.ScopeRel)
		if !ok {
			return scanFolder{}, "", false, nil
		}
	}
	active, err := projectroot.ActiveRoot(tc.Source.Roots, tc.Source.ActiveRootID)
	if err != nil || root.ID != active.ID || root.Outside {
		return scanFolder{}, "", false, nil //nolint:nilerr // Without an active folder the path is in none.
	}
	rel := projectroot.ScopeRel(root, resolved.Abs)
	if !filepath.IsLocal(rel) {
		return scanFolder{}, "", false, nil
	}
	for _, folder := range s.Folders {
		if folder.RootID != root.ID || folder.Incarnation == "" {
			continue
		}
		dir, err := scanbase.CanonicalPath(root.Path)
		if err != nil {
			return scanFolder{}, "", false, err
		}
		if dir == folder.CanonicalPath {
			return scanFolder{}, "", false, fmt.Errorf("worker scan requires an isolated folder")
		}
		owner := &scanbase.WorkerSource{
			WorkerID: s.workerID, JobID: tc.Identity.WorkerJobID, ParentSessionID: s.parentID,
			ProjectID: s.ProjectID, RootID: root.ID, Incarnation: folder.Incarnation, ProjectRoot: folder.CanonicalPath,
		}
		root.Path = dir
		return scanFolder{root: root, worker: owner, authority: folder}, rel, true, nil
	}
	return scanFolder{}, "", false, nil
}

// Only materialize permitted files from a private directory target.
func (folder scanFolder) workerFiles(ctx context.Context, coord scanbase.ScanCoordinator, snapshot string, paths []string) ([]string, error) {
	var files []string
	for _, target := range paths {
		entries, err := coord.SnapshotStore().EntriesUnder(ctx, snapshot, folder.root.Path, target)
		if err != nil {
			return nil, err
		}
		start := len(files)
		for _, entry := range entries {
			if folder.authority.Inventory.PathReadable(entry.Path) {
				files = append(files, entry.Path)
			}
		}
		if len(files) == start {
			return nil, &toolrejection.ToolReject{Code: policycode.SandboxReadPathDenied, Data: map[string]any{"path": target}}
		}
	}
	return scanbase.NormalizeScanPaths(files), nil
}
