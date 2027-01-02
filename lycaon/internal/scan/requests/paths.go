package requests

import (
	"context"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/access"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// folder is one project folder of a request. Without paths it is scanned whole.
type folder struct {
	root      projectroot.RootRef
	paths     []string
	scanners  []scanbase.ScannerMeta
	worker    *scanbase.WorkerSource
	authority access.AuthorizedFolder
}

// resolveFolders groups the named paths by project folder, in order of first
// appearance. Only a request outside a worker that names no path is for a whole
// folder: a worker scans its own copy.
func resolveFolders(ctx context.Context, r recordrelations.WriteRequest, paths []string, tctx tools.ToolContext, scope access.CallerScope) ([]folder, error) {
	if paths == nil && tctx.Source.WorkerBranchRoot == "" {
		active, err := projectpaths.ResolveRead(ctx, nil, tctx, ".")
		if err != nil {
			return nil, err
		}
		return []folder{{root: active.Root}}, nil
	}
	if paths == nil {
		paths = []string{"."}
	}
	if len(paths) == 0 {
		return nil, r.RefuseValue("paths", "one_or_more_paths_required")
	}
	var folders []folder
	index := make(map[string]int)
	for _, modelPath := range paths {
		if modelPath == "" {
			return nil, r.RefuseValue("paths", "empty_path")
		}
		target, rel, err := resolveTarget(ctx, r, modelPath, tctx, scope)
		if err != nil {
			return nil, err
		}
		n, seen := index[target.root.Path]
		if !seen {
			n = len(folders)
			index[target.root.Path] = n
			folders = append(folders, target)
		}
		folders[n].paths = append(folders[n].paths, rel)
	}
	return folders, nil
}

func resolveTarget(ctx context.Context, r recordrelations.WriteRequest, modelPath string, tctx tools.ToolContext, scope access.CallerScope) (folder, string, error) {
	resolved, err := projectpaths.ResolveRead(ctx, nil, tctx, modelPath)
	if err != nil {
		return folder{}, "", err
	}
	if resolved.Root.Path == "" || resolved.Root.External || resolved.Root.Outside || resolved.External {
		return folder{}, "", r.RefuseValue("paths", "path_outside_folders")
	}
	target, rel := folder{root: resolved.Root}, resolved.ScopeRel
	if tctx.Source.WorkerBranchRoot != "" {
		target, rel, err = branchTarget(scope, tctx, resolved, modelPath)
	} else if target.root.Path, err = scanbase.CanonicalPath(resolved.Root.Path); err == nil {
		target.authority, _ = scope.FolderForPath(target.root.Path)
	}
	if err != nil {
		return folder{}, "", err
	}
	if rel == "" {
		return folder{}, "", r.RefuseValue("paths", "path_outside_folders")
	}
	if target.authority.RootID == "" || target.authority.RootID != target.root.ID ||
		(rel != "." && !target.authority.Inventory.PathReadable(rel)) {
		return folder{}, "", &toolrejection.ToolReject{Code: policycode.SandboxReadPathDenied, Data: map[string]any{"path": modelPath}}
	}
	return target, rel, nil
}

// freeze fixes what a scan of the folder's paths will read. The runner reads the
// manifest that passed the check, even if the folder changes before it starts.
func (f folder) freeze(ctx context.Context, coord scanbase.ScanCoordinator, categories []api.ScanCategory) (target, error) {
	snapshot, head, err := coord.PublishSourceGeneration(ctx, f.root.Path)
	if err != nil {
		return target{}, err
	}
	paths, err := scanbase.ValidateSnapshotTargets(ctx, coord.SnapshotStore(), snapshot, f.paths)
	if err != nil {
		return target{}, err
	}
	if f.worker != nil && f.authority.Inventory.Readable != nil {
		if paths, err = f.workerFiles(ctx, coord, snapshot.ID, paths); err != nil {
			return target{}, err
		}
	}
	frozen := target{
		Folder: f.root.Path, Paths: paths, SnapshotID: snapshot.ID, HeadSHA: head,
		Categories: categories, Worker: f.worker,
	}
	for _, scanner := range f.scanners {
		frozen.Scanners = append(frozen.Scanners, scanner.ID)
	}
	return frozen, nil
}

// files are the host paths that the folder's paths name.
func (f folder) files() []string {
	out := make([]string, len(f.paths))
	for i, rel := range f.paths {
		out[i] = filepath.Join(f.root.Path, filepath.FromSlash(rel))
	}
	return out
}
