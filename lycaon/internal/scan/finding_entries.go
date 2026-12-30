package scan

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func loadFindingEntries(ctx context.Context, q *db.Queries, setID string) ([]api.SecurityFinding, error) {
	rows, err := q.FindingEntries(ctx, setID)
	if err != nil {
		return nil, err
	}
	findings := make([]api.SecurityFinding, 0, len(rows))
	for _, row := range rows {
		var finding api.SecurityFinding
		if err := json.Unmarshal([]byte(row), &finding); err != nil {
			return nil, err
		}
		findings = append(findings, finding)
	}
	return findings, nil
}

func loadFindingRollup(ctx context.Context, q *db.Queries, setID string) (findingRollup, bool, error) {
	raw, err := q.GetFindingRollup(ctx, setID)
	if db.IsNoRows(err) {
		return findingRollup{}, false, nil
	}
	if err != nil {
		return findingRollup{}, false, err
	}
	var rollup findingRollup
	if err := json.Unmarshal([]byte(raw), &rollup); err != nil {
		return findingRollup{}, false, err
	}
	return rollup, true, nil
}

func publishScanSummary(ctx context.Context, q *db.Queries, scan *api.CodeScan) error {
	summary := ApplyScanView(scan, "summary")
	if summary.FindingSetID != "" {
		rollup, ok, err := loadFindingRollup(ctx, q, summary.FindingSetID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("finding rollup missing for set %s", summary.FindingSetID)
		}
		summary.FindingsCount = rollup.Count
		summary.FindingsStored = new(rollup.Count)
		summary.FindingsByLevel = rollup.ByLevel
		summary.FindingsByKind = rollup.ByKind
		summary.UnmappedCount = rollup.Unmapped
		summary.TopLocations = mergeFindingRollups([]findingRollup{rollup}).TopLocations
	}
	raw, err := literaljson.Marshal(summary)
	if err != nil {
		return err
	}
	list := *summary
	list.Guidance = nil
	list.TargetPaths = nil
	list.DeletedPaths = nil
	listRaw, err := literaljson.Marshal(list)
	if err != nil {
		return err
	}
	return q.PutScanSummary(ctx, db.PutScanSummaryParams{ScanID: scan.ID, SummaryJson: string(raw), ListJson: string(listRaw)})
}

// Summary serves the persisted detail-free projection of a scan transition.
func (c *CoordinatorImpl) Summary(ctx context.Context, id string) (*api.CodeScan, error) {
	if c == nil || c.reads == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	raw, err := c.reads.tx.queries.GetScanSummary(ctx, id)
	if db.IsNoRows(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var summary api.CodeScan
	if err := json.Unmarshal([]byte(raw), &summary); err != nil {
		return nil, err
	}
	pruned, err := c.reads.tx.queries.GetHistoryBodyPrunedAt(ctx, db.GetHistoryBodyPrunedAtParams{Class: "scan_detail", OwnerID: summary.ID})
	if err != nil && !db.IsNoRows(err) {
		return nil, err
	}
	summary.DetailPrunedAt = pruned
	return &summary, nil
}
