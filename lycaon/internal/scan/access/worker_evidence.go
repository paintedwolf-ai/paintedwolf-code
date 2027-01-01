package access

import (
	"context"

	"github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

// WorkerScans lists the scans that one call may read, as evidence for a worker.
type WorkerScans struct {
	Scope       CallerScope
	Coordinator scan.ScanCoordinator
	Passes      *scan.FullPassStore
}

var _ scan.WorkerScanLister = WorkerScans{}

// ListByWorkflowRunID returns the readable scans of a workflow run.
func (v WorkerScans) ListByWorkflowRunID(ctx context.Context, runID string) ([]api.CodeScan, error) {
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

// List returns the newest readable scans of the folders, at most limit.
func (v WorkerScans) List(ctx context.Context, paths []string, limit int) ([]api.CodeScan, error) {
	query := scan.PageQuery{Limit: scan.BoundedScanPageLimit(limit)}
	var visible []api.CodeScan
	for {
		page, err := v.Coordinator.ListPage(ctx, paths, query)
		if err != nil {
			return nil, err
		}
		for _, row := range page.Scans {
			folder, ok, err := v.Scope.AuthorizeScan(ctx, v.Passes, &row)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			full, err := v.Coordinator.Get(ctx, row.ID)
			if err != nil {
				return nil, err
			}
			if full == nil {
				continue
			}
			if narrowed, ok := v.workerEvidence(*full, folder); ok {
				visible = append(visible, narrowed)
			}
			if len(visible) == query.Limit {
				return visible, nil
			}
		}
		if page.NextCursor == "" {
			return visible, nil
		}
		query.Cursor = page.NextCursor
	}
}

func (v WorkerScans) workerEvidence(row api.CodeScan, folder AuthorizedFolder) (api.CodeScan, bool) {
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
