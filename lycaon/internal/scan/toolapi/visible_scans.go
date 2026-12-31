package toolapi

import (
	"context"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerScans resolves the same invocation policy as the registered scan tools.
func (v ResultViews) WorkerScans(ctx context.Context, tctx tools.ToolContext, coord scan.ScanCoordinator) (scan.WorkerScanLister, error) {
	scope, err := v.resolveCallerScope(ctx, tctx)
	if err != nil || !scope.Enforced || len(scope.Folders) == 0 {
		return nil, err
	}
	return visibleScans{Scope: scope, Coordinator: coord, Passes: v.FullPasses}, nil
}

// visibleScans applies the same folder and path policy to tool pages and worker evidence.
type visibleScans struct {
	Scope       CallerScope
	Coordinator scan.ScanCoordinator
	Passes      *scan.FullPassStore
}

func (v visibleScans) ListByWorkflowRunID(ctx context.Context, runID string) ([]api.CodeScan, error) {
	rows, err := v.Coordinator.ListByWorkflowRunID(ctx, runID)
	if err != nil {
		return nil, err
	}
	var visible []api.CodeScan
	for _, row := range rows {
		folder, ok, err := v.Scope.AuthorizeScan(ctx, v.Passes, &row)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		if narrowed, visibleRow := v.workerEvidence(row, folder); visibleRow {
			visible = append(visible, narrowed)
		}
	}
	return visible, nil
}

func (v visibleScans) List(ctx context.Context, paths []string, limit int) ([]api.CodeScan, error) {
	rows, _, err := v.page(ctx, paths, limit, true)
	return rows, err
}

func (v visibleScans) workerEvidence(row api.CodeScan, folder AuthorizedFolder) (api.CodeScan, bool) {
	narrowed, counts, withheld := v.Scope.NarrowScan(row, folder)
	if scan.QueryableStatus(row.Status) && !counts.Known {
		return api.CodeScan{}, false
	}
	if withheld && narrowed.FindingsCount == 0 && len(narrowed.TargetPaths)+len(narrowed.DeletedPaths) == 0 {
		return api.CodeScan{}, false
	}
	if withheld {
		narrowed.CoverageStatus = api.ScanCoveragePartial
	}
	return narrowed, true
}

// Only another authorized row can establish truncation.
func (v visibleScans) page(ctx context.Context, paths []string, limit int, worker bool) ([]api.CodeScan, bool, error) {
	limit = scan.BoundedScanPageLimit(limit)
	query := scan.PageQuery{Limit: limit}
	var visible []api.CodeScan
	for {
		page, err := v.Coordinator.ListPage(ctx, paths, query)
		if err != nil {
			return nil, false, err
		}
		if !v.Scope.Enforced {
			return page.Scans, page.NextCursor != "", nil
		}
		for _, row := range page.Scans {
			folder, ok, err := v.Scope.AuthorizeScan(ctx, v.Passes, &row)
			if err != nil {
				return nil, false, err
			}
			if !ok {
				continue
			}
			if len(visible) == limit {
				return visible, true, nil
			}
			full, err := v.Coordinator.Get(ctx, row.ID)
			if err != nil {
				return nil, false, err
			}
			if full == nil {
				continue
			}
			if worker {
				narrowed, ok := v.workerEvidence(*full, folder)
				if !ok {
					continue
				}
				visible = append(visible, narrowed)
				if len(visible) == limit {
					return visible, false, nil
				}
				continue
			}
			narrowed, _, _ := v.Scope.NarrowScan(*full, folder)
			if compact := scan.ProjectListScan(&narrowed); compact != nil {
				narrowed = *compact
			}
			visible = append(visible, narrowed)
		}
		if page.NextCursor == "" {
			return visible, false, nil
		}
		query.Cursor = page.NextCursor
	}
}
