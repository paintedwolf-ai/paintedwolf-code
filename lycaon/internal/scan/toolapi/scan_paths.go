package toolapi

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type scanFolder struct {
	root      projectroot.RootRef
	paths     []string
	scanners  []scanbase.ScannerMeta
	worker    *scanbase.WorkerSource
	authority AuthorizedFolder
}

func invalidScanPaths(field string) error {
	return toolrejection.RejectInvalidArguments(policycode.ToolArgsInvalid, map[string]any{
		"tool": "scan_pack", "field": field,
	})
}

// Only omission requests a full pass. Explicit paths stay with the root
// projectpaths resolved, in order of first appearance.
func resolveScanPaths(ctx context.Context, args map[string]any, tctx tools.ToolContext, scope CallerScope) ([]scanFolder, error) {
	raw, supplied := args["paths"]
	if !supplied && tctx.Source.WorkerBranchRoot != "" {
		raw = []any{"."}
	} else if !supplied {
		active, err := projectpaths.ResolveRead(ctx, nil, tctx, ".")
		if err != nil {
			return nil, err
		}
		return []scanFolder{{root: active.Root}}, nil
	}
	list, ok := raw.([]any)
	if !ok || len(list) == 0 {
		return nil, invalidScanPaths("paths")
	}
	var folders []scanFolder
	index := make(map[string]int)
	for i, item := range list {
		modelPath, ok := item.(string)
		if !ok || modelPath == "" {
			return nil, invalidScanPaths(fmt.Sprintf("paths[%d]", i))
		}
		resolved, err := projectpaths.ResolveRead(ctx, nil, tctx, modelPath)
		if err != nil {
			return nil, err
		}
		target := scanFolder{root: resolved.Root}
		rel := resolved.ScopeRel
		if resolved.Root.Path == "" || resolved.Root.External || resolved.Root.Outside || resolved.External {
			return nil, invalidScanPaths(fmt.Sprintf("paths[%d]", i))
		}
		if tctx.Source.WorkerBranchRoot != "" {
			target, rel, err = scope.branchTarget(tctx, resolved, modelPath)
			if err != nil {
				return nil, err
			}
		} else {
			target.root.Path, err = scanbase.CanonicalPath(resolved.Root.Path)
			if err != nil {
				return nil, err
			}
			target.authority, _ = scope.FolderForPath(target.root.Path)
		}
		if rel == "" {
			return nil, invalidScanPaths(fmt.Sprintf("paths[%d]", i))
		}
		if !scope.Enforced || target.authority.RootID == "" || target.authority.RootID != target.root.ID ||
			(rel != "." && !target.authority.Inventory.PathReadable(rel)) {
			return nil, &toolrejection.ToolReject{Code: policycode.SandboxReadPathDenied, Data: map[string]any{"path": modelPath}}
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

// Freeze every input before creating the first scan. The runner must read
// the same manifests that passed the check, even if a folder changes later.
func enqueuePathScanPack(ctx context.Context, coord scanbase.ScanCoordinator, folders []scanFolder, sessionID string) ([]string, error) {
	requests := make([]scanbase.EnqueueRequest, len(folders))
	for i, folder := range folders {
		snapshot, head, err := coord.PublishSourceGeneration(ctx, folder.root.Path)
		if err != nil {
			return nil, err
		}
		paths, err := scanbase.ValidateSnapshotTargets(ctx, coord.SnapshotStore(), snapshot, folder.paths)
		if err != nil {
			return nil, err
		}
		if folder.worker != nil && folder.authority.Inventory.Readable != nil {
			paths, err = folder.workerFiles(ctx, coord, snapshot.ID, paths)
			if err != nil {
				return nil, err
			}
		}
		requests[i] = scanbase.EnqueueRequest{
			WorkerSource: folder.worker,
			ProjectDir:   folder.root.Path, Paths: paths, TargetKind: api.ScanTargetPaths,
			SourceSnapshotID: snapshot.ID, HeadSHA: head,
			SessionID: sessionID, Trigger: api.ScanTriggerScanPack,
		}
	}
	var ids []string
	for i, req := range requests {
		records, err := scanbase.EnqueueMatchingScanners(ctx, coord, folders[i].scanners, req)
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			ids = append(ids, record.ID)
		}
	}
	return ids, nil
}
