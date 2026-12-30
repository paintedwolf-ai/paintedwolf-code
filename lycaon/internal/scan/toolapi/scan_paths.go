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
	root     projectroot.RootRef
	paths    []string
	scanners []scanbase.ScannerMeta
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
	if !supplied {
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
		root := resolved.Root
		if resolved.ScopeRel == "" || root.Path == "" || root.External || root.Outside || resolved.External {
			return nil, invalidScanPaths(fmt.Sprintf("paths[%d]", i))
		}
		if scope.Enforced {
			canonical, err := scanbase.CanonicalPath(root.Path)
			if err != nil {
				return nil, err
			}
			folder, ok := scope.FolderForPath(canonical)
			if !ok || folder.RootID != root.ID || !folder.Inventory.PathReadable(resolved.ScopeRel) {
				return nil, &toolrejection.ToolReject{Code: policycode.SandboxReadPathDenied, Data: map[string]any{"path": modelPath}}
			}
			root.Path = canonical
		}
		n, seen := index[root.Path]
		if !seen {
			n = len(folders)
			index[root.Path] = n
			folders = append(folders, scanFolder{root: root})
		}
		folders[n].paths = append(folders[n].paths, resolved.ScopeRel)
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
		requests[i] = scanbase.EnqueueRequest{
			ProjectDir: folder.root.Path, Paths: paths, TargetKind: api.ScanTargetPaths,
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
